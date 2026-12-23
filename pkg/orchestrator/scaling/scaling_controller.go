package scaling

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Controller manages scaling operations for services
type Controller interface {
	// Start the scaling controller
	Start(ctx context.Context) error

	// Stop the scaling controller
	Stop()

	// CreateScalingOperation creates a new scaling operation
	CreateScalingOperation(ctx context.Context, service *types.Service, params types.ScalingOperationParams) error

	// GetActiveOperation gets the active scaling operation for a service
	GetActiveOperation(ctx context.Context, namespace, serviceName string) (*types.ScalingOperation, error)

	// CancelPendingStops cancels the service's operations to scale to 0 that
	// have not finished, for a restart that comes after them.
	CancelPendingStops(ctx context.Context, namespace, serviceName string) error
}

// checkService refuses a service the operation must not write to. Call it
// inside the write: the service can be deleted and created again at any time.
func checkService(op *types.ScalingOperation, service *types.Service) error {
	if op.ServiceID != "" && service.ID != op.ServiceID {
		return fmt.Errorf("service %s/%s was deleted and created again", op.Namespace, op.ServiceName)
	}
	if service.Metadata != nil && service.Metadata.DeletionTimestamp != nil {
		return fmt.Errorf("service %s/%s is being deleted", op.Namespace, op.ServiceName)
	}
	return nil
}

// Controller manages scaling operations for services
type scalingController struct {
	store            store.Store
	logger           log.Logger
	ops              sync.Map // operation ID → context.CancelFunc, for each running gradual operation
	locks            sync.Map // ns/name → *sync.Mutex, see lock
	wg               sync.WaitGroup
	ctx              context.Context
	cancel           context.CancelFunc
	operationWatchCh <-chan store.WatchEvent
}

// scaleChanged stops a gradual operation whose service was scaled by
// something else since its last step: a cast, a release or a restart.
type scaleChanged struct{ scale int }

func (e scaleChanged) Error() string {
	return fmt.Sprintf("the scale was changed to %d by another request", e.scale)
}

// lock serialises, per service, everything that decides which request wins:
// applying an operation, a gradual step, and cancelling operations. Without it
// a step already past its check could land after the request that cancelled it.
func (c *scalingController) lock(namespace, name string) func() {
	m, _ := c.locks.LoadOrStore(namespace+"/"+name, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// newer reports whether a was asked for after b.
func newer(a, b *types.ScalingOperation) bool {
	if !a.StartTime.Equal(b.StartTime) {
		return a.StartTime.After(b.StartTime)
	}
	return a.ID > b.ID
}

// NewController creates a new scaling controller
func NewController(store store.Store, logger log.Logger) Controller {
	return &scalingController{
		store:  store,
		logger: logger.WithComponent("scaling-controller"),
	}
}

// Start the scaling controller
func (c *scalingController) Start(ctx context.Context) error {
	c.logger.Info("Starting scaling controller")

	// Create context with cancel for all operations
	c.ctx, c.cancel = context.WithCancel(ctx)

	// Read what a restart interrupted before the watch opens, so that each
	// operation is either recovered or watched, never both.
	var interrupted []types.ScalingOperation
	if err := c.store.ListAll(ctx, types.ResourceTypeScalingOperation, &interrupted); err != nil {
		c.logger.Error("Failed to list scaling operations to recover", log.Err(err))
	}

	// Start watching scaling operations
	operationWatchCh, err := c.store.Watch(c.ctx, types.ResourceTypeScalingOperation, "")
	if err != nil {
		return fmt.Errorf("failed to watch scaling operations: %w", err)
	}
	c.operationWatchCh = operationWatchCh

	// Start a goroutine to process scaling operation events
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.watchScalingOperations()
	}()

	// Recover any in-progress scaling operations that might have been interrupted by a server restart
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.recoverInProgressOperations(c.ctx, interrupted)

		// After recovering operations, check if any are at target scale and should be completed
		c.checkOperationsAtTargetScale(c.ctx)
	}()

	return nil
}

// Stop the scaling controller
func (c *scalingController) Stop() {
	c.logger.Info("Stopping scaling controller")

	// Cancel context to stop all operations
	if c.cancel != nil {
		c.cancel()
	}

	// Wait for all goroutines to finish
	c.wg.Wait()
}

// Watch scaling operations
func (c *scalingController) watchScalingOperations() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case event, ok := <-c.operationWatchCh:
			if !ok {
				c.logger.Error("Scaling operation watch channel closed, restarting watch")
				// Try to restart the watch
				watchCh, err := c.store.Watch(c.ctx, types.ResourceTypeScalingOperation, "")
				if err != nil {
					c.logger.Error("Failed to restart scaling operation watch", log.Err(err))
					time.Sleep(5 * time.Second) // Backoff before retry
					continue
				}
				c.operationWatchCh = watchCh
				continue
			}

			// Only handle created and updated events
			if event.Type != store.WatchEventCreated && event.Type != store.WatchEventUpdated {
				continue
			}

			// Process scaling operation events SERIALLY, in the order the
			// store delivers them (which is creation order). This previously
			// ran in a per-event goroutine, which let two immediate ops for the
			// same service race their read-modify-write of service.Scale: e.g.
			// `rune restart`'s 1→0 then 0→1 could have the scale-DOWN write land
			// last, stranding the service at Scale=0 ("restart goes 1→0 and
			// hangs; restart again to come back"). Serial processing makes the
			// last-created op deterministically win. Immediate scaling is a
			// couple of store writes (fast); gradual scaling still runs in its
			// own long-lived goroutine (see startGradualScaling), so this does
			// not block the watch loop on long operations.
			c.processScalingOperationEvent(c.ctx, event)
		}
	}
}

// Process a scaling operation event
func (c *scalingController) processScalingOperationEvent(ctx context.Context, event store.WatchEvent) {
	scalingOp, ok := event.Resource.(*types.ScalingOperation)
	if !ok {
		c.logger.Error("Failed to convert event resource to ScalingOperation",
			log.Any("event", event))
		return
	}

	// For newly created operations, start the scaling process
	if event.Type == store.WatchEventCreated && scalingOp.Status == types.ScalingOperationStatusInProgress {
		c.logger.Info("Processing new scaling operation",
			log.Str("service", scalingOp.ServiceName),
			log.Str("operation_id", scalingOp.ID),
			log.Int("current", scalingOp.CurrentScale),
			log.Int("target", scalingOp.TargetScale))

		c.startOperation(ctx, scalingOp)
	}
}

// startOperation applies a new operation, the newest request for its service
// unless a later one is already waiting.
func (c *scalingController) startOperation(ctx context.Context, created *types.ScalingOperation) {
	unlock := c.lock(created.Namespace, created.ServiceName)
	defer unlock()

	// The event's copy may predate a restart cancelling it.
	var op types.ScalingOperation
	if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, created.Namespace, created.ID, &op); err != nil {
		c.logger.Error("Failed to read new scaling operation", log.Str("operation_id", created.ID), log.Err(err))
		return
	}
	if op.Status != types.ScalingOperationStatusInProgress {
		return
	}
	if err := c.supersedeOthers(ctx, &op); err != nil {
		c.logger.Error("Failed to supersede scaling operations", log.Str("operation_id", op.ID), log.Err(err))
		return
	}
	if op.Status != types.ScalingOperationStatusInProgress {
		return
	}

	if op.Mode == types.ScalingModeGradual {
		// Every older request has been applied or cancelled by now, so the
		// scale read here is the one the first step must find.
		var service types.Service
		err := c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service)
		if err == nil {
			err = c.startGradualScaling(ctx, &op, service.Scale)
		}
		if err != nil {
			// Left in progress, it would run at the next start instead.
			c.abandonOperation(ctx, &op, err)
		}
		return
	}
	if err := c.executeImmediateScaling(ctx, &op); err != nil {
		c.logger.Error("Failed to execute immediate scaling",
			log.Str("service", op.ServiceName),
			log.Str("operation_id", op.ID),
			log.Err(err))
	}
}

// supersedeOthers cancels the service's unfinished operations older than op,
// or op itself if a later one is waiting. Call it holding the service's lock.
func (c *scalingController) supersedeOthers(ctx context.Context, op *types.ScalingOperation) error {
	pending, err := c.pendingOperations(ctx, op.Namespace, op.ServiceName)
	if err != nil {
		return err
	}
	var older []*types.ScalingOperation
	for _, other := range pending {
		switch {
		case other.ID == op.ID:
		case newer(other, op):
			return c.cancelOperation(ctx, op, supersededBy(other))
		default:
			older = append(older, other)
		}
	}
	for _, other := range older {
		if err := c.cancelOperation(ctx, other, supersededBy(op)); err != nil {
			return err
		}
	}
	return nil
}

func supersededBy(op *types.ScalingOperation) string {
	return fmt.Sprintf("superseded by a later request to scale to %d", op.TargetScale)
}

// pendingOperations lists the service's operations still in progress.
func (c *scalingController) pendingOperations(ctx context.Context, namespace, name string) ([]*types.ScalingOperation, error) {
	var all []types.ScalingOperation
	if err := c.store.List(ctx, types.ResourceTypeScalingOperation, namespace, &all); err != nil {
		return nil, fmt.Errorf("failed to list scaling operations: %w", err)
	}
	var pending []*types.ScalingOperation
	for i := range all {
		if all[i].ServiceName == name && all[i].Status == types.ScalingOperationStatusInProgress {
			pending = append(pending, &all[i])
		}
	}
	return pending, nil
}

// cancelOperation ends an operation a later request replaced, and stops its
// steps if it is gradual. Call it holding the service's lock.
func (c *scalingController) cancelOperation(ctx context.Context, op *types.ScalingOperation, reason string) error {
	c.logger.Info("Cancelling scaling operation",
		log.Str("operation_id", op.ID),
		log.Str("service", op.ServiceName),
		log.Str("reason", reason))
	if cancel, ok := c.ops.LoadAndDelete(op.ID); ok {
		cancel.(context.CancelFunc)()
	}
	op.Status = types.ScalingOperationStatusCancelled
	op.EndTime = time.Now()
	op.FailureReason = reason
	return c.store.Update(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op)
}

// CancelPendingStops cancels the service's unfinished operations to scale to 0.
func (c *scalingController) CancelPendingStops(ctx context.Context, namespace, serviceName string) error {
	unlock := c.lock(namespace, serviceName)
	defer unlock()
	pending, err := c.pendingOperations(ctx, namespace, serviceName)
	if err != nil {
		return err
	}
	for _, op := range pending {
		if op.TargetScale != 0 {
			continue
		}
		if err := c.cancelOperation(ctx, op, "superseded by a restart"); err != nil {
			return err
		}
	}
	return nil
}

// CreateScalingOperation creates a new scaling operation for a service
func (c *scalingController) CreateScalingOperation(ctx context.Context, service *types.Service, params types.ScalingOperationParams) error {
	// Create scaling operation
	id := params.ID
	if id == "" {
		id = fmt.Sprintf("scale-%s-%d", service.Name, time.Now().UnixNano())
	}
	op := &types.ScalingOperation{
		ID:           id,
		Namespace:    service.Namespace,
		ServiceName:  service.Name,
		ServiceID:    service.ID,
		CurrentScale: params.CurrentScale,
		TargetScale:  params.TargetScale,
		StepSize:     params.StepSize,
		Interval:     params.IntervalSeconds,
		StartTime:    time.Now(),
		Status:       types.ScalingOperationStatusInProgress,
		Mode:         types.ScalingModeImmediate,
	}

	if params.IsGradual {
		op.Mode = types.ScalingModeGradual
	}

	c.logger.Info("Creating scaling operation",
		log.Str("service", service.Name),
		log.Int("from", params.CurrentScale),
		log.Int("to", params.TargetScale),
		log.Bool("gradual", params.IsGradual))

	// Store the operation
	if err := c.store.Create(ctx, types.ResourceTypeScalingOperation, service.Namespace, op.ID, op); err != nil {
		return fmt.Errorf("failed to store scaling operation: %w", err)
	}

	return nil
}

// Execute immediate scaling by updating the service directly
func (c *scalingController) executeImmediateScaling(ctx context.Context, op *types.ScalingOperation) error {
	// The scale is written before the operation is marked completed: the
	// other way round, a crash in between loses the request, while this way
	// round the next start finds the service at the target and completes it.
	// Set ONLY Scale (+ UpdatedAt), atomically, on the freshly-read service.
	// Using UpdateFunc means a concurrent status write from the reconciler can't
	// clobber the new Scale (RFC #129) — which is exactly the lost update behind
	// the `rune restart` 1→0→hang bug.
	var service types.Service
	err := c.store.UpdateFunc(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service, func() error {
		if err := checkService(op, &service); err != nil {
			return err
		}
		if service.Metadata == nil {
			service.Metadata = &types.ServiceMetadata{}
		}
		if service.Scale != op.TargetScale {
			// Persist the restart-restore hint: a non-zero target IS the last
			// non-zero scale; a scale-to-zero remembers what it had before, so
			// `rune restart` on a stopped service comes back at the right size.
			// (The API handler used to set this on a fetched copy that was
			// never written back — cast-created services had it empty.)
			if op.TargetScale > 0 {
				service.Metadata.LastNonZeroScale = op.TargetScale
			} else if service.Scale > 0 {
				service.Metadata.LastNonZeroScale = service.Scale
			}
			service.Scale = op.TargetScale
			// Scale is a desired-state change the reconciler must act on. Bump
			// Generation so the resulting watch event isn't mistaken for a
			// status-only update; the reconciler advances ObservedGeneration
			// once it has created/removed instances to match (RFC #129 Phase 2).
			service.Metadata.Generation++
		}
		service.Metadata.UpdatedAt = time.Now()
		return nil
	}, store.WithOrchestrator())
	if err != nil {
		if ferr := c.failOperation(ctx, op, fmt.Sprintf("failed to update service scale: %v", err)); ferr != nil {
			c.logger.Error("Failed to mark scaling operation as failed", log.Str("operation_id", op.ID), log.Err(ferr))
		}
		return err
	}

	return c.completeOperation(ctx, op)
}

// startGradualScaling starts a goroutine to handle gradual scaling. scale is
// the service's scale when it starts; a step that finds another stops.
func (c *scalingController) startGradualScaling(ctx context.Context, op *types.ScalingOperation, scale int) error {
	// Any older operation for the service was cancelled before this one
	// started, so only a second start of the same operation is refused.
	opCtx, opCancel := context.WithCancel(ctx)
	if _, exists := c.ops.LoadOrStore(op.ID, opCancel); exists {
		opCancel()
		return fmt.Errorf("scaling operation %s is already running", op.ID)
	}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer c.ops.Delete(op.ID)
		defer opCancel()
		c.runGradualScaling(ctx, opCtx, op, scale)
	}()

	return nil
}

// runGradualScaling takes one step at once and then one per interval, until
// the operation ends or opCtx is cancelled.
func (c *scalingController) runGradualScaling(ctx, opCtx context.Context, op *types.ScalingOperation, scale int) {
	expect := scale
	// step reports whether the operation goes on.
	step := func() bool {
		unlock := c.lock(op.Namespace, op.ServiceName)
		defer unlock()
		if opCtx.Err() != nil { // cancelled while waiting for the lock
			return false
		}
		if err := c.processScalingStep(ctx, op, &expect); err != nil {
			c.abandonOperation(ctx, op, err)
			return false
		}
		var current types.ScalingOperation
		if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, &current); err != nil {
			c.logger.Error("Failed to get scaling operation status",
				log.Str("service", op.ServiceName),
				log.Err(err))
			return false
		}
		return current.Status == types.ScalingOperationStatusInProgress
	}

	if !step() {
		return
	}
	ticker := time.NewTicker(time.Duration(op.Interval) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-opCtx.Done():
			return
		case <-ticker.C:
			if !step() {
				return
			}
		}
	}
}

// processScalingStep takes the next step. expect is the scale the last step
// left; any other means something else scaled the service, and ends the
// operation. Call it holding the service's lock.
func (c *scalingController) processScalingStep(ctx context.Context, op *types.ScalingOperation, expect *int) error {
	// Get fresh copy of operation
	var currentOp types.ScalingOperation
	if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, &currentOp); err != nil {
		return fmt.Errorf("failed to get scaling operation: %w", err)
	}

	if currentOp.Status != types.ScalingOperationStatusInProgress {
		c.logger.Debug("Scaling operation no longer in progress, skipping step",
			log.Str("operation_id", op.ID),
			log.Str("status", string(currentOp.Status)))
		return nil
	}

	// Get service
	var service types.Service
	if err := c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service); err != nil {
		return fmt.Errorf("failed to get service: %w", err)
	}
	if err := checkService(op, &service); err != nil {
		return err
	}

	c.logger.Debug("Processing scaling step",
		log.Str("operation_id", op.ID),
		log.Str("service", op.ServiceName),
		log.Int("current_scale", service.Scale),
		log.Int("target_scale", op.TargetScale))

	// Update the operation with actual current scale
	if currentOp.CurrentScale != service.Scale {
		currentOp.CurrentScale = service.Scale
		if err := c.store.Update(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, &currentOp); err != nil {
			c.logger.Error("Failed to update operation with current scale",
				log.Str("operation_id", op.ID),
				log.Err(err))
		}
	}

	// If we've already reached the target scale, complete the operation
	if service.Scale == op.TargetScale {
		c.logger.Info("Target scale already reached, completing operation",
			log.Str("operation_id", op.ID),
			log.Str("service", op.ServiceName),
			log.Int("scale", service.Scale))
		return c.completeOperation(ctx, &currentOp)
	}
	if service.Scale != *expect {
		return c.cancelOperation(ctx, &currentOp, scaleChanged{service.Scale}.Error())
	}

	// Calculate next scale
	var nextScale int
	if op.TargetScale > service.Scale {
		nextScale = min(service.Scale+op.StepSize, op.TargetScale)
	} else {
		nextScale = max(service.Scale-op.StepSize, op.TargetScale)
	}

	if service.Scale != nextScale {
		err := c.writeStep(ctx, op, service.Scale, nextScale)
		var changed scaleChanged
		if errors.As(err, &changed) {
			return c.cancelOperation(ctx, &currentOp, changed.Error())
		}
		if err != nil {
			return fmt.Errorf("failed to update service scale: %w", err)
		}
		*expect = nextScale
	}

	// Check if we've reached the target
	if nextScale == op.TargetScale {
		c.logger.Info("Target scale reached, completing operation",
			log.Str("operation_id", op.ID),
			log.Str("service", op.ServiceName),
			log.Int("scale", nextScale))
		return c.completeOperation(ctx, &currentOp)
	}

	return nil
}

// writeStep moves the service from one step to the next. It sets only Scale
// and what goes with it, so a concurrent status write can't clobber the step.
func (c *scalingController) writeStep(ctx context.Context, op *types.ScalingOperation, from, next int) error {
	c.logger.Info("Updating service scale",
		log.Str("operation_id", op.ID),
		log.Str("service", op.ServiceName),
		log.Int("from", from),
		log.Int("to", next))
	var fresh types.Service
	return c.store.UpdateFunc(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &fresh, func() error {
		if err := checkService(op, &fresh); err != nil {
			return err
		}
		if fresh.Scale != from { // a cast or release, which take no lock
			return scaleChanged{fresh.Scale}
		}
		if fresh.Metadata == nil {
			fresh.Metadata = &types.ServiceMetadata{}
		}
		// Persist the restart-restore hint. Use the OPERATION's endpoints, not
		// the intermediate step: a gradual 5→0 must remember 5 (what the user
		// had), not the 1 of its final non-zero step; a gradual up/down to N>0
		// remembers N.
		if op.TargetScale > 0 {
			fresh.Metadata.LastNonZeroScale = op.TargetScale
		} else if op.CurrentScale > 0 {
			fresh.Metadata.LastNonZeroScale = op.CurrentScale
		}
		fresh.Scale = next
		// Each step is a new desired scale; bump Generation so the reconciler
		// treats it as a real change.
		fresh.Metadata.Generation++
		fresh.Metadata.UpdatedAt = time.Now()
		return nil
	}, store.WithOrchestrator())
}

// completeOperation marks a scaling operation as completed
func (c *scalingController) completeOperation(ctx context.Context, op *types.ScalingOperation) error {
	c.logger.Info("Completing scaling operation",
		log.Str("operation_id", op.ID),
		log.Str("service", op.ServiceName),
		log.Int("from", op.CurrentScale),
		log.Int("to", op.TargetScale))

	op.Status = types.ScalingOperationStatusCompleted
	op.EndTime = time.Now()
	return c.store.Update(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op)
}

// failOperation marks a scaling operation as failed
func (c *scalingController) failOperation(ctx context.Context, op *types.ScalingOperation, reason string) error {
	op.Status = types.ScalingOperationStatusFailed
	op.EndTime = time.Now()
	op.FailureReason = reason
	return c.store.Update(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op)
}

// abandonOperation records that an operation stopped early, since
// nothing takes it up again while the server runs. A shutdown is not a
// failure: the operation resumes at the next start.
func (c *scalingController) abandonOperation(ctx context.Context, op *types.ScalingOperation, cause error) {
	if ctx.Err() != nil {
		return
	}
	c.logger.Error("Scaling stopped",
		log.Str("service", op.ServiceName),
		log.Str("operation_id", op.ID),
		log.Err(cause))
	if err := c.failOperation(ctx, op, cause.Error()); err != nil {
		c.logger.Error("Failed to mark scaling operation as failed",
			log.Str("operation_id", op.ID),
			log.Err(err))
	}
}

// GetActiveOperation gets the active scaling operation for a service
func (c *scalingController) GetActiveOperation(ctx context.Context, namespace, serviceName string) (*types.ScalingOperation, error) {
	var operations []types.ScalingOperation
	err := c.store.List(ctx, types.ResourceTypeScalingOperation, namespace, &operations)
	if err != nil {
		return nil, err
	}

	var activeOp *types.ScalingOperation
	for _, op := range operations {
		if op.ServiceName == serviceName && op.Status == types.ScalingOperationStatusInProgress {
			if activeOp == nil || op.StartTime.After(activeOp.StartTime) {
				op := op // Create new variable to avoid loop variable capture
				activeOp = &op
			}
		}
	}

	return activeOp, nil
}

// recoverInProgressOperations resumes the given operations that were still in progress
// when the server was shut down or crashed
func (c *scalingController) recoverInProgressOperations(ctx context.Context, operations []types.ScalingOperation) {
	c.logger.Info("Checking for in-progress scaling operations to recover")

	// Only a service's newest request may resume. Older versions left some
	// operations in progress that a later request had replaced.
	newest := map[string]*types.ScalingOperation{}
	for i := range operations {
		key := operations[i].Namespace + "/" + operations[i].ServiceName
		if n := newest[key]; n == nil || newer(&operations[i], n) {
			newest[key] = &operations[i]
		}
	}

	var recoveredCount int
	for i := range operations {
		op := &operations[i]
		if op.Status != types.ScalingOperationStatusInProgress {
			continue
		}
		if err := c.recoverOperation(ctx, op, newest[op.Namespace+"/"+op.ServiceName]); err != nil {
			c.abandonOperation(ctx, op, fmt.Errorf("failed to recover: %w", err))
			continue
		}
		recoveredCount++
	}

	c.logger.Info("Scaling operation recovery complete", log.Int("recovered", recoveredCount))
}

// recoverOperation finishes, resumes or cancels one interrupted operation. An
// error means it cannot go on.
func (c *scalingController) recoverOperation(ctx context.Context, op, newest *types.ScalingOperation) error {
	unlock := c.lock(op.Namespace, op.ServiceName)
	defer unlock()
	// A request made since the start may have cancelled it already.
	if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op); err != nil {
		return fmt.Errorf("failed to read scaling operation: %w", err)
	}
	if op.Status != types.ScalingOperationStatusInProgress {
		return nil
	}
	if newest.ID != op.ID {
		return c.cancelOperation(ctx, op, supersededBy(newest))
	}
	var service types.Service
	if err := c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service); err != nil {
		return fmt.Errorf("failed to get service: %w", err)
	}
	if err := checkService(op, &service); err != nil {
		return err
	}
	if op.ServiceID == "" { // stored before it was recorded
		op.ServiceID = service.ID
	}

	c.logger.Info("Recovering in-progress scaling operation",
		log.Str("service", op.ServiceName),
		log.Str("namespace", op.Namespace),
		log.Str("operation_id", op.ID),
		log.Int("current_service_scale", service.Scale),
		log.Int("target_scale", op.TargetScale),
		log.Str("start_time", op.StartTime.Format(time.RFC3339)))

	switch {
	case time.Since(op.StartTime) > time.Hour:
		return fmt.Errorf("started more than an hour ago")
	case service.Scale == op.TargetScale:
		return c.completeOperation(ctx, op)
	case op.Mode == types.ScalingModeGradual && !leftBy(op, service.Scale):
		return c.cancelOperation(ctx, op, scaleChanged{service.Scale}.Error())
	case op.Mode == types.ScalingModeGradual:
		return c.startGradualScaling(ctx, op, service.Scale)
	default:
		return c.executeImmediateScaling(ctx, op)
	}
}

// leftBy reports whether a gradual operation's own steps could have left the
// service at scale. Each step records the scale it starts from, then moves
// one step on.
func leftBy(op *types.ScalingOperation, scale int) bool {
	next := min(op.CurrentScale+op.StepSize, op.TargetScale)
	if op.TargetScale < op.CurrentScale {
		next = max(op.CurrentScale-op.StepSize, op.TargetScale)
	}
	return scale == op.CurrentScale || scale == next
}

// checkOperationsAtTargetScale looks for any in-progress operations where the target scale has already been reached
func (c *scalingController) checkOperationsAtTargetScale(ctx context.Context) {
	c.logger.Info("Checking for operations where target scale is already reached")

	// Get list of namespaces
	var namespaces []types.Namespace
	err := c.store.List(ctx, types.ResourceTypeNamespace, "", &namespaces)
	if err != nil {
		c.logger.Warn("Failed to list namespaces, will try default namespace", log.Err(err))
		namespaces = []types.Namespace{{Name: "default"}}
	}

	var completedCount int

	// Process each namespace
	for _, ns := range namespaces {
		// Get all in-progress operations for this namespace
		var operations []types.ScalingOperation
		err := c.store.List(ctx, types.ResourceTypeScalingOperation, ns.Name, &operations)
		if err != nil {
			c.logger.Error("Failed to list scaling operations",
				log.Str("namespace", ns.Name),
				log.Err(err))
			continue
		}

		c.logger.Debug("Checking operations in namespace",
			log.Str("namespace", ns.Name),
			log.Int("count", len(operations)))

		// Check each operation
		for _, op := range operations {
			// Skip operations that aren't in progress
			if op.Status != types.ScalingOperationStatusInProgress {
				continue
			}

			// Get the service
			var service types.Service
			if err := c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service); err != nil {
				c.logger.Error("Failed to get service for operation check",
					log.Str("service", op.ServiceName),
					log.Str("namespace", op.Namespace),
					log.Err(err))
				continue
			}
			if checkService(&op, &service) != nil {
				continue // its own next step fails it
			}

			// If service is already at target scale, complete the operation
			if service.Scale == op.TargetScale {
				c.logger.Info("Service already at target scale, completing operation",
					log.Str("operation_id", op.ID),
					log.Str("service", op.ServiceName),
					log.Int("scale", service.Scale))

				opCopy := op // Create a copy to avoid issues with variable capture
				if err := c.completeOperation(ctx, &opCopy); err != nil {
					c.logger.Error("Failed to complete operation at target scale",
						log.Str("operation_id", op.ID),
						log.Err(err))
				} else {
					completedCount++
				}
			}
		}
	}

	if completedCount > 0 {
		c.logger.Info("Completed operations that were already at target scale", log.Int("count", completedCount))
	}
}

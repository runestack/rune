package scaling

import (
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"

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
	// have not finished, for a restart that comes after them, and brings back
	// what a gradual one had already taken away.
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
	locks            sync.Map // ns/name → chan struct{}, see lock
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
//
// A channel rather than a mutex: tests on a fake clock can only advance it
// while every goroutine is blocked on a channel or a timer.
func (c *scalingController) lock(namespace, name string) func() {
	v, _ := c.locks.LoadOrStore(namespace+"/"+name, make(chan struct{}, 1))
	ch := v.(chan struct{})
	ch <- struct{}{}
	return func() { <-ch }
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
	c.ctx, c.cancel = store.WithCancelWaitingForDisk(ctx)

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

	// Recover any in-progress scaling operations that might have been
	// interrupted by a server restart, then delete old finished ones.
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.recoverInProgressOperations(c.ctx, interrupted)
		c.pruneLoop(c.ctx)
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
	// Only a new operation is acted on. A delete's record is no operation on
	// Badger, which sends it as a map.
	if event.Type != store.WatchEventCreated {
		return
	}
	scalingOp, ok := event.Resource.(*types.ScalingOperation)
	if !ok {
		c.logger.Error("Failed to convert event resource to ScalingOperation",
			log.Any("event", event))
		return
	}

	// For newly created operations, start the scaling process
	if scalingOp.Status == types.ScalingOperationStatusInProgress {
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
	_ = c.underLock(ctx, created.Namespace, created.ServiceName, func(ctx context.Context) error {
		return c.startLocked(ctx, created)
	})
}

func (c *scalingController) startLocked(ctx context.Context, created *types.ScalingOperation) error {
	// The event's copy may predate a restart cancelling it. Whatever fails
	// here fails the operation: left in progress, a waiting CLI never hears.
	var op types.ScalingOperation
	if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, created.Namespace, created.ID, &op); err != nil {
		return c.abandonOperation(ctx, created, fmt.Errorf("failed to read new scaling operation: %w", err))
	}
	if op.Status != types.ScalingOperationStatusInProgress {
		return nil
	}
	if err := c.supersedeOthers(ctx, &op); err != nil {
		return c.abandonOperation(ctx, &op, fmt.Errorf("failed to supersede earlier requests: %w", err))
	}
	if op.Status != types.ScalingOperationStatusInProgress {
		return nil
	}

	if op.Mode == types.ScalingModeGradual {
		// Every older request has been applied or cancelled by now, so the
		// scale read here is the one the first step must find.
		var service types.Service
		err := c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service)
		if err == nil {
			err = c.recordStartScale(ctx, &op, service.Scale)
		}
		if err == nil {
			err = c.startGradualScaling(ctx, &op, service.Scale)
		}
		if err != nil {
			// Left in progress, it would run at the next start instead.
			return c.abandonOperation(ctx, &op, err)
		}
		return nil
	}
	if err := c.executeImmediateScaling(ctx, &op); err != nil {
		if errors.Is(err, store.ErrDiskSpace) {
			return err
		}
		c.logger.Error("Failed to execute immediate scaling",
			log.Str("service", op.ServiceName),
			log.Str("operation_id", op.ID),
			log.Err(err))
	}
	return nil
}

// underLock runs fn holding the service's lock. It waits for disk space
// before taking the lock, and fn's writes are refused rather than wait: one
// waiting under the lock would hold up a newer request or a restart. If space
// ran out in between, fn runs again once there is room.
func (c *scalingController) underLock(ctx context.Context, namespace, name string, fn func(context.Context) error) error {
	for {
		if err := store.DiskGuardOf(c.store).AwaitWrite(ctx); err != nil {
			return err
		}
		unlock := c.lock(namespace, name)
		err := fn(store.RefuseWhenFull(ctx))
		unlock()
		if !errors.Is(err, store.ErrDiskSpace) {
			return err
		}
	}
}

// supersedeOthers cancels the service's unfinished operations older than op,
// or op itself if a later one is waiting. Call it holding the service's lock.
func (c *scalingController) supersedeOthers(ctx context.Context, op *types.ScalingOperation) error {
	pending, err := c.pendingOperations(ctx, op.Namespace, op.ServiceName, op.ServiceID)
	if err != nil {
		return err
	}
	var older []*types.ScalingOperation
	for _, other := range pending {
		switch {
		case other.ID == op.ID:
		case newer(other, op):
			op.SupersededBy = other.ID
			return c.cancelOperation(ctx, op, supersededBy(other))
		default:
			older = append(older, other)
		}
	}
	for _, other := range older {
		other.SupersededBy = op.ID
		if err := c.cancelOperation(ctx, other, supersededBy(op)); err != nil {
			return err
		}
	}
	return nil
}

func supersededBy(op *types.ScalingOperation) string {
	return fmt.Sprintf("superseded by a later request to scale to %d", op.TargetScale)
}

// pendingOperations lists the service's operations still in progress. Given a
// service ID, it leaves out those of an earlier service with the name, which
// fail by themselves at their next write.
func (c *scalingController) pendingOperations(ctx context.Context, namespace, name, serviceID string) ([]*types.ScalingOperation, error) {
	var all []types.ScalingOperation
	if err := c.store.List(ctx, types.ResourceTypeScalingOperation, namespace, &all); err != nil {
		return nil, fmt.Errorf("failed to list scaling operations: %w", err)
	}
	var pending []*types.ScalingOperation
	for i := range all {
		earlier := serviceID != "" && all[i].ServiceID != "" && all[i].ServiceID != serviceID
		if all[i].ServiceName == name && all[i].Status == types.ScalingOperationStatusInProgress && !earlier {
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
	op.Status = types.ScalingOperationStatusCancelled
	op.EndTime = time.Now()
	op.FailureReason = reason
	if err := c.store.Update(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op); err != nil {
		return err // still in progress, so its steps go on
	}
	if cancel, ok := c.ops.LoadAndDelete(op.ID); ok {
		cancel.(context.CancelFunc)()
	}
	return nil
}

// CancelPendingStops cancels the service's unfinished operations to scale to 0.
func (c *scalingController) CancelPendingStops(ctx context.Context, namespace, serviceName string) error {
	unlock := c.lock(namespace, serviceName)
	defer unlock()
	ctx = store.RefuseWhenFull(ctx) // a restart reports a full disk, not wait under the lock
	pending, err := c.pendingOperations(ctx, namespace, serviceName, "")
	if err != nil {
		return err
	}
	var stops []*types.ScalingOperation
	var stepped *types.ScalingOperation
	for _, op := range pending {
		if op.TargetScale == 0 {
			stops = append(stops, op)
			if op.Mode == types.ScalingModeGradual {
				stepped = op
			}
		}
	}
	// Steps are undone first: if that fails, the stop is still pending for the
	// next restart to undo. Once undone, a stop left pending by a failed cancel
	// finds the scale changed at its next step, and ends.
	if stepped != nil {
		if err := c.undoSteps(ctx, stepped); err != nil {
			return err
		}
	}
	for _, op := range stops {
		if err := c.cancelOperation(ctx, op, "superseded by a restart"); err != nil {
			return err
		}
	}
	return nil
}

// undoSteps puts a service back at its last non-zero scale after a cancelled
// gradual stop has taken it part way down: a restart means running as before.
// The stop's first step recorded that scale.
func (c *scalingController) undoSteps(ctx context.Context, op *types.ScalingOperation) error {
	c.startingAgain(ctx, op, 1)
	var service types.Service
	return c.store.UpdateFunc(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service, func() error {
		if checkService(op, &service) != nil || service.Metadata == nil {
			return store.ErrSkipUpdate
		}
		// Only a scale the stop's own last step left: not one it has yet to
		// step from, nor one a cast set since.
		if service.Scale >= op.CurrentScale || !leftBy(op, service.Scale) ||
			service.Metadata.LastNonZeroScale <= service.Scale {
			return store.ErrSkipUpdate
		}
		service.Scale = service.Metadata.LastNonZeroScale
		service.Metadata.Generation++
		service.Metadata.UpdatedAt = time.Now()
		return nil
	}, store.WithOrchestrator())
}

// startingAgain forgets the restart pauses of a stopped service that is about
// to be scaled to scale. Before the write: the pass it starts must not find
// them, and one that saw the service at 0 may never run.
func (c *scalingController) startingAgain(ctx context.Context, op *types.ScalingOperation, scale int) {
	var service types.Service
	if scale == 0 || c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service) != nil || service.Scale != 0 {
		return
	}
	instancectl.ForgetPauses(ctx, c.store, &service, c.logger)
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
		StartScale:   params.CurrentScale,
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
	c.startingAgain(ctx, op, op.TargetScale)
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
	if err != nil && !errors.Is(err, store.ErrDiskSpace) {
		if ferr := c.failOperation(ctx, op, fmt.Sprintf("failed to update service scale: %v", err)); ferr != nil {
			c.logger.Error("Failed to mark scaling operation as failed", log.Str("operation_id", op.ID), log.Err(ferr))
		}
	}
	if err != nil {
		return err
	}
	return c.completeOperation(ctx, op)
}

// startGradualScaling starts a goroutine to handle gradual scaling. scale is
// the service's scale when it starts; a step that finds another stops.
func (c *scalingController) startGradualScaling(ctx context.Context, op *types.ScalingOperation, scale int) error {
	// Any older operation for the service was cancelled before this one
	// started, so only a second start of the same operation is refused.
	// Its steps wait for space, though the caller's writes may not.
	opCtx, opCancel := context.WithCancel(store.WaitForDisk(ctx, ctx.Done()))
	if _, exists := c.ops.LoadOrStore(op.ID, opCancel); exists {
		opCancel()
		return fmt.Errorf("scaling operation %s is already running", op.ID)
	}

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer c.ops.Delete(op.ID)
		defer opCancel()
		c.runGradualScaling(opCtx, op, scale)
	}()

	return nil
}

// runGradualScaling takes one step at once and then one per interval, until
// the operation ends or opCtx is cancelled. Cancelling it also ends a step's
// wait for disk space.
func (c *scalingController) runGradualScaling(opCtx context.Context, op *types.ScalingOperation, scale int) {
	expect := scale
	var unrecordedSince time.Time // when its completion first couldn't be recorded
	// step reports whether the operation goes on.
	step := func() bool {
		goOn := false
		err := c.underLock(opCtx, op.Namespace, op.ServiceName, func(ctx context.Context) error {
			if opCtx.Err() != nil { // cancelled while waiting
				return nil
			}
			if err := c.processScalingStep(ctx, op, &expect); err != nil {
				if c.stopRecording(op, err, &unrecordedSince) {
					return nil
				}
				if err := c.abandonOperation(ctx, op, err); err != nil {
					return err
				}
			}
			var current types.ScalingOperation
			if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, &current); err != nil {
				// Nothing else takes the operation up while runed runs; the
				// next step reads it again and ends it if it has ended.
				c.logger.Error("Failed to get scaling operation status",
					log.Str("service", op.ServiceName),
					log.Err(err))
				goOn = true
				return nil
			}
			goOn = current.Status == types.ScalingOperationStatusInProgress
			return nil
		})
		return err == nil && goOn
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

// stopRecording says whether to stop trying to record a completion that has
// failed for resumeWithin, leaving the operation to recovery at the next start
// rather than retrying, under the service's lock, at every interval.
func (c *scalingController) stopRecording(op *types.ScalingOperation, err error, since *time.Time) bool {
	if !errors.As(err, new(scaleNotRecorded)) {
		return false
	}
	if since.IsZero() {
		*since = time.Now()
	}
	if time.Since(*since) <= resumeWithin {
		return false
	}
	c.logger.Error("Leaving scaling operation to the next start: its completion could not be recorded for an hour",
		log.Str("operation_id", op.ID), log.Err(err))
	return true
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
	if from == 0 {
		c.startingAgain(ctx, op, next)
	}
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
		// had), not the 1 of its final non-zero step, also when it resumes
		// after a restart of runed; a gradual up/down to N>0 remembers N.
		if op.TargetScale > 0 {
			fresh.Metadata.LastNonZeroScale = op.TargetScale
		} else if from := startScale(op); from > 0 {
			fresh.Metadata.LastNonZeroScale = from
		}
		fresh.Scale = next
		// Each step is a new desired scale; bump Generation so the reconciler
		// treats it as a real change.
		fresh.Metadata.Generation++
		fresh.Metadata.UpdatedAt = time.Now()
		return nil
	}, store.WithOrchestrator())
}

// recordStartScale stores the scale a gradual operation's first step will
// find. The request read the service before older requests were applied, so
// what it saw may be out of date. It is the current scale too: recovery after
// a crash before that step judges the operation by it.
func (c *scalingController) recordStartScale(ctx context.Context, op *types.ScalingOperation, scale int) error {
	if op.StartScale == scale && op.CurrentScale == scale {
		return nil
	}
	return c.store.UpdateFunc(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op, func() error {
		op.StartScale = scale
		op.CurrentScale = scale
		return nil
	})
}

// startScale is the scale op was asked for at. An operation stored before
// that was recorded has only the scale its last step began from.
func startScale(op *types.ScalingOperation) int {
	if op.StartScale > 0 {
		return op.StartScale
	}
	return op.CurrentScale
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
	// The scale is applied by now, and a waiting CLI ends on the service's
	// state, but an operation left in progress is resumed at the next start:
	// try again after a store error. A full disk is returned at once, for the
	// caller to wait for room.
	var err error
	for attempt := range completeAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(err, ctx.Err())
			case <-time.After(completeRetryPause):
			}
		}
		err = c.store.Update(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op)
		if err == nil || errors.Is(err, store.ErrDiskSpace) {
			return err
		}
	}
	return scaleNotRecorded{err}
}

// resumeWithin is how long an operation may be taken up again after it
// stopped: by recovery, or by retrying its completion.
const resumeWithin = time.Hour

const (
	completeAttempts   = 3
	completeRetryPause = 200 * time.Millisecond
)

// scaleNotRecorded is a completion that couldn't be written. The scale is
// applied, so the operation is left in progress rather than failed: a gradual
// one's next step completes it, and recovery at the next start any other.
type scaleNotRecorded struct{ err error }

func (e scaleNotRecorded) Error() string {
	return fmt.Sprintf("the scale is applied, but recording that failed: %v", e.err)
}

func (e scaleNotRecorded) Unwrap() error { return e.err }

// failOperation marks a scaling operation as failed, unless it has ended
// already: one a later request cancelled stays cancelled.
func (c *scalingController) failOperation(ctx context.Context, op *types.ScalingOperation, reason string) error {
	return c.store.UpdateFunc(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op, func() error {
		if op.Status != types.ScalingOperationStatusInProgress {
			return store.ErrSkipUpdate
		}
		op.Status = types.ScalingOperationStatusFailed
		op.EndTime = time.Now()
		op.FailureReason = reason
		return nil
	})
}

// abandonOperation records that an operation stopped early, since
// nothing takes it up again while the server runs. A shutdown is not a
// failure: the operation resumes at the next start.
//
// A full disk fails nothing: it is returned, for underLock to try again once
// there is room. So is a refused write of the failure.
func (c *scalingController) abandonOperation(ctx context.Context, op *types.ScalingOperation, cause error) error {
	if ctx.Err() != nil {
		return nil
	}
	if errors.Is(cause, store.ErrDiskSpace) {
		return cause
	}
	if errors.As(cause, new(scaleNotRecorded)) {
		c.logger.Error("Leaving scaling operation in progress",
			log.Str("operation_id", op.ID), log.Err(cause))
		return nil
	}
	c.logger.Error("Scaling stopped",
		log.Str("service", op.ServiceName),
		log.Str("operation_id", op.ID),
		log.Err(cause))
	if err := c.failOperation(ctx, op, cause.Error()); err != nil {
		c.logger.Error("Failed to mark scaling operation as failed",
			log.Str("operation_id", op.ID),
			log.Err(err))
		if errors.Is(err, store.ErrDiskSpace) {
			return err
		}
	}
	return nil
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

	var recoveredCount int
	for i := range operations {
		op := &operations[i]
		if op.Status != types.ScalingOperationStatusInProgress {
			continue
		}
		if c.recoverOperation(ctx, op, operations) {
			recoveredCount++
		}
	}

	c.logger.Info("Scaling operation recovery complete", log.Int("recovered", recoveredCount))
}

// recoverOperation finishes, resumes or cancels one interrupted operation, or
// fails it if it cannot go on, and reports whether it went on.
func (c *scalingController) recoverOperation(ctx context.Context, op *types.ScalingOperation, all []types.ScalingOperation) bool {
	wentOn := false
	_ = c.underLock(ctx, op.Namespace, op.ServiceName, func(ctx context.Context) error {
		if err := c.recoverLocked(ctx, op, all); err != nil {
			return c.abandonOperation(ctx, op, fmt.Errorf("failed to recover: %w", err))
		}
		wentOn = true
		return nil
	})
	return wentOn
}

func (c *scalingController) recoverLocked(ctx context.Context, op *types.ScalingOperation, all []types.ScalingOperation) error {
	// A request made since the start may have cancelled it already.
	if err := c.store.Get(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, op); err != nil {
		return fmt.Errorf("failed to read scaling operation: %w", err)
	}
	if op.Status != types.ScalingOperationStatusInProgress {
		return nil
	}
	var service types.Service
	if err := c.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service); err != nil {
		return fmt.Errorf("failed to get service: %w", err)
	}
	if err := checkService(op, &service); err != nil {
		return err
	}
	// Only the service's newest request may resume. Older versions left some
	// operations in progress that a later request had replaced.
	if n := newestFor(&service, all); n != nil && n.ID != op.ID {
		op.SupersededBy = n.ID
		return c.cancelOperation(ctx, op, supersededBy(n))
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
	case service.Scale == op.TargetScale: // applied, however long ago
		return c.completeOperation(ctx, op)
	case time.Since(op.StartTime) > resumeWithin:
		return fmt.Errorf("started more than an hour ago")
	case op.Mode == types.ScalingModeGradual && !leftBy(op, service.Scale):
		return c.cancelOperation(ctx, op, scaleChanged{service.Scale}.Error())
	case op.Mode == types.ScalingModeGradual:
		return c.startGradualScaling(ctx, op, service.Scale)
	default:
		return c.executeImmediateScaling(ctx, op)
	}
}

// newestFor is the latest request among all for service, counting those
// stored before operations recorded the service's ID.
func newestFor(service *types.Service, all []types.ScalingOperation) *types.ScalingOperation {
	var n *types.ScalingOperation
	for i := range all {
		o := &all[i]
		if o.Namespace != service.Namespace || o.ServiceName != service.Name ||
			(o.ServiceID != "" && o.ServiceID != service.ID) {
			continue
		}
		if n == nil || newer(o, n) {
			n = o
		}
	}
	return n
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

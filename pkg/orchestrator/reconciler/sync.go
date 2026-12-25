// per-service reconcile: the sync entry point, instance
// collection, scale-down, and existing-instance handling.

package reconciler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// reconcileService ensures that a single service's instances match the desired state
func (r *Reconciler) reconcileService(ctx context.Context, service *types.Service) error {
	// reconcileServices iterates a service snapshot captured at the top of the
	// cycle. A service deleted mid-cycle (DeleteService / `rune release delete`)
	// is still in that stale list, so acting on the stale copy here re-creates
	// instances — and their claimTemplate volumes — for a service the deletion
	// task already removed. Those instances are reaped by the store-orphan
	// sweep, but the re-created volumes leak (orphaned, bound to a gone
	// instance). Re-read the service from the store so a just-deleted service
	// drops out of reconciliation; any error (not-found or transient) means
	// "don't create against stale state this cycle" and the next tick retries.
	var fresh types.Service
	if err := r.store.Get(ctx, types.ResourceTypeService, service.Namespace, service.Name, &fresh); err != nil {
		r.logger.Debug("Skipping reconciliation: service not readable from store (deleted mid-cycle?)",
			log.Str("service", service.Name),
			log.Str("namespace", service.Namespace),
			log.Err(err))
		return nil
	}
	service = &fresh

	r.logger.Debug("Reconciling service",
		log.Str("service", service.Name),
		log.Str("namespace", service.Namespace))

	// Foreground deletion takes precedence over spec reconciliation: a
	// tombstoned service (DeletionTimestamp set) is torn down by
	// reconcileDeletion — instances → volumes → record removal — and is never
	// reconciled toward its spec. This branch replaces the old
	// "skip if Status==Deleted" guard; keying off DeletionTimestamp is what
	// makes the teardown actually run (a bare Status==Deleted would just be
	// skipped) (RFC #129 Phase 4).
	if service.Metadata != nil && service.Metadata.DeletionTimestamp != nil {
		return r.reconcileDeletion(ctx, service)
	}

	// Scale down if needed.
	//
	// Stateless services no longer come through here: their excess is part of
	// the update plan, decided in one place alongside retirement and creation
	// (RUNE-042 §8.1). Two functions independently deciding "which instances
	// die" is exactly how the surged replacement gets torn down out from under
	// an in-flight update — this pass would see Scale+1 instances, call one of
	// them excess, and retire it with no regard for readiness.
	//
	// Stateful services still use it: their slot-based path does not run the
	// planner yet (Phase 5), so nothing else would remove instances above the
	// desired scale.
	if service.Scale == 0 {
		r.forgetPauses(ctx, service)
	}
	if serviceHasStableIdentity(service) {
		if err := r.scaleDownService(ctx, service); err != nil {
			r.logger.Error("Error scaling down service",
				log.Str("service", service.Name),
				log.Err(err))
			// Continue with the rest of reconciliation
		}
	}

	// Ensure we have the right number of instances and they're up to date
	undone := r.ensureServiceInstances(ctx, service)
	if undone != nil {
		r.logger.Error("Error ensuring service instances",
			log.Str("service", service.Name),
			log.Err(undone))
		// Continue with the rest of reconciliation
	}

	// Update service status based on the latest instance data
	if err := r.updateServiceStatus(ctx, service, undone); err != nil {
		r.logger.Error("Failed to update service status",
			log.Str("service", service.Name),
			log.Err(err))
	}

	// Keep dataplane endpoint sets fresh (container IP backfill, VIP proxy,
	// ingress upstream via service VIP).
	if len(service.Ports) > 0 {
		r.instanceController.RepublishService(ctx, service)
	}

	return nil
}

// getServiceInstances retrieves and filters instances for a specific service
// Marks running instances that belong to this service as not orphaned
func (r *Reconciler) getServiceInstances(ctx context.Context, service *types.Service) (*ServiceInstanceData, error) {
	// Get running instances from all runners
	runningInstances, unknown, err := r.instanceController.CollectRunningInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to collect running instances: %w", err)
	}

	// Get existing instances for this service from store
	var storeInstances []types.Instance
	err = r.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &storeInstances)
	if err != nil {
		return nil, fmt.Errorf("failed to get instances for service: %w", err)
	}

	r.logger.Debug("Retrieved instances for service",
		log.Str("service", service.Name),
		log.Int("count", len(storeInstances)))

	// Filter instances for this service, skipping deleted ones
	var serviceInstances []types.Instance
	var orphanedInstances []*types.Instance

	// Track which running instances belong to this service
	serviceRunningInstances := make(map[string]bool)
	ended := make(map[string]bool)

	for _, instance := range storeInstances {
		if instance.ServiceName != service.Name {
			continue
		}
		if run := runningInstances[instance.ID]; run != nil && run.Instance != nil && hasEnded(run.Instance) &&
			run.Instance.ContainerID == instance.ContainerID { // an init step's has the same labels
			ended[instance.ID] = true
		}
		if !instance.CountsTowardScale() {
			// A stopped container is kept for its logs until the retention of
			// its failed instance ends.
			if run := runningInstances[instance.ID]; run != nil && run.Instance != nil {
				run.Instance.Name = instance.Name // not the container's
				if instance.Status == types.InstanceStatusFailed && r.hasStopped(ctx, run.Instance) {
					serviceRunningInstances[instance.ID] = true
				}
			}
			continue
		}
		serviceInstances = append(serviceInstances, instance)
		serviceRunningInstances[instance.ID] = true
	}

	// Check for orphaned instances (running but not in store for this service).
	// Match on BOTH namespace and service name: a same-named service in another
	// namespace on this daemon (e.g. staging/api vs prod/api) is a different
	// service, and matching by name alone made each namespace reap the other's
	// live containers in a continuous loop. Namespace comes from the container's
	// rune.namespace label (docker runner List); if it's empty (pre-label
	// container) we leave the container alone rather than risk a cross-namespace
	// false positive.
	for instanceID, runningInst := range runningInstances {
		if serviceRunningInstances[instanceID] {
			continue
		}
		inst := runningInst.Instance
		if inst == nil {
			continue
		}
		if inst.Namespace != service.Namespace {
			continue // different (or unknown) namespace — not ours to reap
		}
		if inst.ServiceName != service.Name {
			continue
		}
		orphanedInstances = append(orphanedInstances, inst)
	}

	return &ServiceInstanceData{
		Instances:         serviceInstances,
		OrphanedInstances: orphanedInstances,
		Ended:             ended,
		Unknown:           slices.Contains(unknown, runnerTypeOf(service)),
	}, nil
}

// restartedNames returns the names of the service's instances that were stopped
// for a restart and that nothing has replaced yet: those whose replacement may
// start now, and those that must wait after failing again too soon.
func (r *Reconciler) restartedNames(ctx context.Context, service *types.Service) (ready []string, paused []pausedSlot) {
	var all []types.Instance
	if err := r.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &all); err != nil {
		r.logger.Warn("Failed to look up restarted instances",
			log.Str("service", service.Name), log.Err(err))
		return nil, nil
	}
	all = slices.DeleteFunc(all, func(inst types.Instance) bool { return inst.ServiceID != service.ID })
	now := time.Now()
	for _, inst := range instancectl.Restarted(all, now) {
		if at := instancectl.RestartAt(service, &inst); at.After(now) {
			paused = append(paused, pausedSlot{Name: inst.Name, Until: at, How: instancectl.HowItEnded(&inst)})
			continue
		}
		ready = append(ready, inst.Name)
	}
	return ready, paused
}

// forgetPauses lets a stopped service start at once when it is scaled up again:
// whoever does that means it to, as after `rune restart`.
func (r *Reconciler) forgetPauses(ctx context.Context, service *types.Service) {
	var all []types.Instance
	if err := r.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &all); err != nil {
		return
	}
	all = slices.DeleteFunc(all, func(inst types.Instance) bool { return inst.ServiceID != service.ID })
	for _, inst := range instancectl.Restarted(all, time.Now()) {
		if instancectl.RestartAt(service, &inst).IsZero() {
			continue
		}
		var fresh types.Instance
		err := r.store.UpdateFunc(ctx, types.ResourceTypeInstance, inst.Namespace, inst.ID, &fresh, func() error {
			if !instancectl.ForgetStreak(&fresh) {
				return store.ErrSkipUpdate
			}
			return nil
		})
		if err != nil {
			r.logger.Warn("Failed to forget the pause of a stopped service",
				log.Str("instance", inst.ID), log.Err(err))
		}
	}
}

// pausedSlot is an instance name that waits before its replacement starts.
type pausedSlot struct {
	Name  string
	Until time.Time
	How   string // how it ended last, if known
}

// holdPaused wakes the service when the first pause is over, and gives the
// reason for its status.
func (r *Reconciler) holdPaused(service *types.Service, paused []pausedSlot) error {
	first := slices.MinFunc(paused, func(a, b pausedSlot) int { return a.Until.Compare(b.Until) })
	if r.queue != nil {
		r.queue.AddAfter(serviceKey(service), time.Until(first.Until))
	}
	how := ""
	if first.How != "" {
		how = ": " + first.How // a cast that started during the pause saw no crash
	}
	return restartPaused(fmt.Sprintf("%s keeps failing%s; it is replaced at %s",
		first.Name, how, first.Until.UTC().Format(time.RFC3339)))
}

func runnerTypeOf(service *types.Service) types.RunnerType {
	if service.Runtime == types.RuntimeTypeProcess {
		return types.RunnerTypeProcess
	}
	return types.RunnerTypeDocker
}

// hasStopped tells whether a listed container has stopped, also if that was
// only after it was listed.
func (r *Reconciler) hasStopped(ctx context.Context, listed *types.Instance) bool {
	if !mayBeRunning(listed) {
		return true
	}
	again, unknown, err := r.instanceController.CollectRunningInstances(ctx)
	if err != nil || len(unknown) > 0 {
		return false
	}
	now := again[listed.ID]
	return now == nil || now.Instance == nil || !mayBeRunning(now.Instance)
}

// mayBeRunning is for an instance as the runner lists it.
func mayBeRunning(listed *types.Instance) bool {
	return !hasEnded(listed) && listed.Status != types.InstanceStatusPending
}

func hasEnded(listed *types.Instance) bool {
	switch listed.Status {
	case types.InstanceStatusFailed, types.InstanceStatusStopped, types.InstanceStatusExited:
		return true
	}
	return false
}

// scaleDownService removes excess instances when the desired scale is lower than current
func (r *Reconciler) scaleDownService(ctx context.Context, service *types.Service) error {
	// Get existing instances for this service
	instanceData, err := r.getServiceInstances(ctx, service)
	if err != nil {
		return err
	}

	// A paused slot keeps its place: its replacement is the one with its data.
	_, paused := r.restartedNames(ctx, service)
	holding := 0
	for i := range service.Scale {
		name := generateInstanceName(service, i)
		if slices.ContainsFunc(paused, func(p pausedSlot) bool { return p.Name == name }) &&
			!slices.ContainsFunc(instanceData.Instances, func(inst types.Instance) bool { return inst.Name == name }) {
			holding++
		}
	}
	if len(instanceData.Instances)+holding <= service.Scale {
		return nil // No scaling down needed
	}

	r.logger.Info("Scaling down service",
		log.Str("service", service.Name),
		log.Int("current", len(instanceData.Instances)),
		log.Int("desired", service.Scale))

	// Sort instances by creation time (newest first). If zero timestamps in tests, sort by name for stability
	sort.Slice(instanceData.Instances, func(i, j int) bool {
		a := instanceData.Instances[i]
		b := instanceData.Instances[j]
		if !a.CreatedAt.IsZero() || !b.CreatedAt.IsZero() {
			return a.CreatedAt.After(b.CreatedAt)
		}
		// Fallback for tests where CreatedAt may be zero: sort by name ascending
		return a.Name < b.Name
	})

	excess := len(instanceData.Instances) + holding - service.Scale
	for _, instance := range outsideSlots(service, instanceData.Instances)[:excess] {
		if instance.Status == types.InstanceStatusTerminating {
			continue // reapStuckTerminating finishes it
		}
		r.logger.Info("Removing excess instance",
			log.Str("service", service.Name),
			log.Str("instance", instance.ID))
		r.recordFailure(ctx, service, &instance)

		// Always remove from health monitoring
		// (regardless of current service.Health configuration)
		r.healthController.RemoveInstance(instance.ID)

		// One that can't be stopped is kept: the service may scale up again,
		// and the new instance would get the same volume.
		r.retire(ctx, &instance, true)
	}

	return nil
}

// outsideSlots returns the instances that do not hold one of the service's
// slots, in the order to remove them: those without a slot of their own, then
// the highest slots. Age must not decide: the oldest replica is usually the
// first slot's, and removing it only gets it created again. If two hold the
// same slot, the first one given keeps it.
func outsideSlots(service *types.Service, instances []types.Instance) []types.Instance {
	free := make(map[string]bool, service.Scale)
	for i := range service.Scale {
		free[generateInstanceName(service, i)] = true
	}
	var outside []types.Instance
	for _, inst := range instances {
		if free[inst.Name] {
			free[inst.Name] = false
			continue
		}
		outside = append(outside, inst)
	}
	slot := func(inst types.Instance) int {
		i, err := strconv.Atoi(strings.TrimPrefix(inst.Name, service.Name+"-"))
		if err != nil || i < service.Scale {
			return math.MaxInt
		}
		return i
	}
	slices.SortStableFunc(outside, func(a, b types.Instance) int { return cmp.Compare(slot(b), slot(a)) })
	return outside
}

// reconcileExistingInstance updates an existing instance, recreating it if necessary
func (r *Reconciler) reconcileExistingInstance(ctx context.Context, service *types.Service, instance *types.Instance) error {
	r.logger.Debug("Reconciling existing instance",
		log.Str("service", service.Name),
		log.Str("instance", instance.ID))

	// Stuck-in-create record: ContainerEverCreatedAt is nil so we
	// know the runner never accepted a container for this UUID. The
	// classification already routed it here (the slot is held).
	//
	//   * Last tried for an older version — the current one is tried
	//     now, whatever the old one's backoff or Stalled said: a cast of
	//     the fix must not wait for the broken version's retries. The
	//     retry records the current version, so this happens once per
	//     version.
	//   * Status=Stalled — retries exhausted. `rune restart <service>`
	//     re-arms the slot. Do nothing this tick.
	//   * Status=Failed — backoff schedule controls the next attempt.
	//     If NextCreateAttemptAt has not yet passed, leave alone.
	//     Otherwise call RetryCreateInstance against the same UUID.
	if instance.ContainerEverCreatedAt == nil &&
		(instance.Status == types.InstanceStatusStalled || instance.Status == types.InstanceStatusFailed) {
		if !instancectl.WaitsForCurrentVersion(service, instance) {
			if instance.Status == types.InstanceStatusStalled {
				return nil
			}
			if instance.NextCreateAttemptAt != nil && time.Now().Before(*instance.NextCreateAttemptAt) {
				return nil
			}
		}
		if err := r.instanceController.RetryCreateInstance(ctx, service, instance); err != nil {
			r.logger.Warn("Retry create on stuck-in-create instance failed; backoff scheduled",
				log.Str("service", service.Name),
				log.Str("instance", instance.Name),
				log.Int("attempt", instance.CreateAttempts),
				log.Err(err))
		}
		return nil
	}

	// Health monitoring must attach even when in-place update is not
	// yet possible (instance still Starting while the container boots).
	if service.Health != nil {
		if err := r.healthController.AddInstance(service, instance); err != nil {
			r.logger.Error("Failed to add instance to health monitoring",
				log.Str("instance", instance.ID),
				log.Err(err))
		}
	}

	// Try to update the instance in-place
	if err := r.instanceController.UpdateInstance(ctx, service, instance); err != nil {
		// Check if the error indicates that recreation is needed
		if r.isRecreationRequired(err) {
			return r.recreateInstance(ctx, service, instance)
		}
		// Some other update error occurred
		return fmt.Errorf("failed to update instance: %w", err)
	}

	return nil
}

// recreateInstance ends an instance that turned out not to run when it was to
// be updated in place: a container that ended with code 0 shows as stopped,
// not broken, and any can end after it was classified. It is ended as a broken
// one is, so a crash keeps its record and its replacement waits as after any
// other; the next pass, which the record's change starts, fills the slot.
func (r *Reconciler) recreateInstance(ctx context.Context, service *types.Service, instance *types.Instance) error {
	r.logger.Info("Instance requires recreation",
		log.Str("service", service.Name),
		log.Str("instance", instance.Name))
	if r.endBroken(ctx, service, instance, true) {
		return r.waiting(service, instance.Name)
	}
	return nil
}

// createNewInstance creates a new instance for a service. ordinal is the
// per-replica slot index, stored on the instance for stable volume binding.
func (r *Reconciler) createNewInstance(ctx context.Context, service *types.Service, instanceName string, ordinal int) error {
	r.logger.Info("Creating instance to achieve desired scale",
		log.Str("service", service.Name),
		log.Str("instance", instanceName))

	newInstance, err := r.instanceController.CreateInstance(ctx, service, instanceName, ordinal)
	if err != nil {
		return fmt.Errorf("failed to create instance: %w", err)
	}

	// Add the instance to health monitoring if applicable
	if service.Health != nil {
		if err := r.healthController.AddInstance(service, newInstance); err != nil {
			r.logger.Error("Failed to add instance to health monitoring",
				log.Str("instance", instanceName),
				log.Err(err))
			// Continue anyway
		}
	}

	return nil
}

// isRecreationRequired checks if an error from UpdateInstance indicates that
// the instance needs to be recreated rather than updated in-place
func (r *Reconciler) isRecreationRequired(err error) bool {
	if err == nil || errors.Is(err, instancectl.ErrUnknownState) {
		return false
	}

	// Check for the specific error message pattern from UpdateInstance
	return strings.Contains(err.Error(), "requires recreation") ||
		strings.Contains(err.Error(), "incompatible") ||
		strings.Contains(err.Error(), "cannot be updated in-place")
}

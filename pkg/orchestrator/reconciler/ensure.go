// bringing instance counts to desired: stateful ordinals,
// stateless slots, and update planning.

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/types"
)

// ensureServiceInstances makes sure we have the right number of instances and they're up to date
func (r *Reconciler) ensureServiceInstances(ctx context.Context, service *types.Service) error {
	// If the service declares dependencies, gate instance CREATION until they
	// are ready — creation only, not the whole pass.
	//
	// This used to return early, which was harmless while scale-down ran
	// ahead of it in reconcileService. Now that stateless excess removal
	// lives in the plan, an early return also suppresses retirement: a
	// service whose dependency went unready would ignore `rune scale`
	// entirely, keeping every instance up while the operator watched the
	// command time out. Blocking creates while still honouring the desired
	// scale downward is both what the log line claims and the safer half.
	createsBlocked := false
	if len(service.Dependencies) > 0 {
		ready, err := r.dependenciesReady(ctx, service)
		if err != nil {
			r.logger.Error("Dependency readiness check failed",
				log.Str("service", service.Name),
				log.Err(err))
			// Be safe: do not create against an unknown dependency state.
			createsBlocked = true
		} else if !ready {
			r.logger.Info("Delaying instance creation; dependencies not ready",
				log.Str("service", service.Name),
				log.Str("namespace", service.Namespace))
			createsBlocked = true
		}
	}

	// Get existing instances for this service
	instanceData, err := r.getServiceInstances(ctx, service)
	if err != nil {
		return err
	}
	r.logger.Debug("Ensuring service instances",
		log.Str("service", service.Name),
		log.Int("desired", service.Scale),
		log.Int("current", len(instanceData.Instances)))

	r.endRepairTurn(ctx, service)

	// Stateful services (per-replica volume claimTemplates) keep stable
	// {service}-{ordinal} slot names so replicas rebind their volumes across
	// restarts; stateless services get unique {service}-{shorthash} names per
	// lifetime (#84). The two need different reconcile identity models — slot
	// matching vs. count-based — so dispatch here.
	if serviceHasStableIdentity(service) {
		return r.ensureStatefulInstances(ctx, service, instanceData, createsBlocked)
	}
	return r.ensureStatelessInstances(ctx, service, instanceData, createsBlocked)
}

// ensureStatefulInstances reconciles a service whose replicas have stable
// ordinal identity. For each slot 0..Scale-1 it looks up the {service}-{ordinal}
// instance by name: a compatible one is reconciled in place, an incompatible one
// is deleted and recreated in the same slot, and a missing one is created. This
// is the StatefulSet-style model where the name *is* the slot key.
func (r *Reconciler) ensureStatefulInstances(ctx context.Context, service *types.Service, instanceData *ServiceInstanceData, createsBlocked bool) error {
	// One that can't be stopped is kept: it may still be writing to the volume
	// its replacement would get.
	r.reapStuckTerminating(ctx, service, instanceData, true)
	instanceData.Instances = slices.DeleteFunc(instanceData.Instances, func(inst types.Instance) bool {
		return inst.Status == types.InstanceStatusDeleted
	})

	views, err := r.classifyInstances(ctx, service, instanceData)
	if err != nil {
		return err
	}
	stale := r.pickStale(service, views, createsBlocked)
	var undone error
	// With creates blocked, only restarted slots are filled; a paused one is
	// still looked at, to wake the service when its pause ends.
	var restarted []string
	if createsBlocked {
		ready, paused := r.restartedNames(ctx, service)
		restarted = ready
		for _, p := range paused {
			restarted = append(restarted, p.Name)
		}
	}

	for i := 0; i < service.Scale; i++ {
		// Generate instance name
		instanceName := generateInstanceName(service, i)
		if createsBlocked && !slices.Contains(restarted, instanceName) {
			continue
		}

		existingInstance, oldMayRun := r.slotHolder(ctx, service, instanceData, views, instanceName)
		if existingInstance != nil && !(oldMayRun && neverStarted(existingInstance)) {
			// Update existing instance
			if err := r.reconcileExistingInstance(ctx, service, existingInstance); err != nil {
				r.logger.Error("Failed to reconcile existing instance",
					log.Str("service", service.Name),
					log.Str("instance", instanceName),
					log.Err(err))
				// Continue with other instances
			}
			continue
		}

		stale = nil // one change at a time
		if oldMayRun {
			undone = r.waiting(service, instanceName)
			continue
		}
		// Looked up now: the holder can have ended just above.
		_, paused := r.restartedNames(ctx, service)
		if i := slices.IndexFunc(paused, func(p pausedSlot) bool { return p.Name == instanceName }); i >= 0 {
			undone = r.holdPaused(service, paused[i:i+1])
			continue
		}
		r.logger.Info("creating new instance", log.Json("instanceName", instanceName))
		// Create a new instance — i is the per-replica slot ordinal.
		if err := r.createNewInstance(ctx, service, instanceName, i); err != nil {
			r.logger.Error("Failed to create new instance",
				log.Str("service", service.Name),
				log.Str("instance", instanceName),
				log.Err(err))
			// Continue with other instances
		}
	}

	if stale != nil {
		return r.replaceStale(ctx, service, stale, stale.Instance.Name, slotOf(service, stale.Instance))
	}
	return undone
}

// slotHolder returns the compatible instance that holds a slot, if there is
// one, and tears down any others. oldMayRun tells whether another container may
// still be running for it.
func (r *Reconciler) slotHolder(ctx context.Context, service *types.Service, data *ServiceInstanceData, views []instanceView, name string) (holder *types.Instance, oldMayRun bool) {
	oldMayRun = orphanMayRun(service, data, name)
	for j := range data.Instances {
		inst := &data.Instances[j]
		switch {
		case inst.Name != name:
		case views[j].Terminating:
			oldMayRun = true
		case views[j].Class == instancectl.CompatOK:
			return inst, oldMayRun
		case views[j].Class == instancectl.CompatBroken:
			r.logger.Info("Replacing broken instance",
				log.Str("service", service.Name),
				log.Str("instance", name),
				log.Str("reason", views[j].Reason))
			oldMayRun = r.endBroken(ctx, service, inst, true) || oldMayRun
		default:
			r.logger.Info("Instance incompatible, will recreate",
				log.Str("service", service.Name),
				log.Str("instance", name),
				log.Str("reason", views[j].Reason))
			r.recordFailure(ctx, service, inst)
			// Always remove the old instance from health monitoring
			// (regardless of current service.Health configuration)
			r.healthController.RemoveInstance(inst.ID)
			oldMayRun = r.retire(ctx, inst, true) || oldMayRun
		}
	}
	return nil, oldMayRun
}

// endBroken tears down an instance that isn't running any more, and tells
// whether its container may still be running. One that crashed is stopped for
// a restart instead, as after a failed health check: its record stays, and the
// replacement of the same name may have to wait.
func (r *Reconciler) endBroken(ctx context.Context, service *types.Service, inst *types.Instance, keepIfRunning bool) (mayRun bool) {
	r.healthController.RemoveInstance(inst.ID)
	crashed := inst.ServiceID == service.ID && r.instanceController.RecordFailure(ctx, inst)
	if !crashed {
		return r.retire(ctx, inst, keepIfRunning)
	}
	err := r.instanceController.RestartInstance(ctx, inst, instancectl.RestartReasonFailure)
	switch {
	case errors.Is(err, instancectl.ErrInstanceKept):
		return true // another teardown of it runs
	case err != nil:
		r.logger.Error("Failed to stop a crashed instance",
			log.Str("instance", inst.ID), log.Err(err))
		return true
	}
	return false
}

// retire tears down an instance that is to be replaced, and tells whether its
// container may still be running.
func (r *Reconciler) retire(ctx context.Context, inst *types.Instance, keepIfRunning bool) (mayRun bool) {
	err := r.instanceController.RetireInstance(ctx, inst, keepIfRunning)
	if err != nil {
		r.logger.Error("Failed to retire instance",
			log.Str("instance", inst.ID), log.Err(err))
	}
	return err != nil && inst.Status != types.InstanceStatusDeleted
}

// orphanMayRun tells whether a container may be running that has no instance
// any more, and that a new instance of that name must not run beside. An empty
// name stands for any. Housekeeping removes such containers.
func orphanMayRun(service *types.Service, data *ServiceInstanceData, name string) bool {
	container := service.Namespace + "-" + name // the runner lists them by container name
	return data.Unknown || slices.ContainsFunc(data.OrphanedInstances, func(o *types.Instance) bool {
		return mayBeRunning(o) && (name == "" || o.Name == name || strings.HasPrefix(o.Name, container+"-"))
	})
}

// neverStarted is for an instance that the next reconcile may create a
// container for.
func neverStarted(inst *types.Instance) bool {
	return inst.ContainerEverCreatedAt == nil &&
		(inst.Status == types.InstanceStatusFailed || inst.Status == types.InstanceStatusStalled)
}

// undoneError is why a pass left something undone that was asked for, in words
// for the service's status. It must not change from one pass to the next for
// the same reason: each status write makes the service reconcile again.
type undoneError string

func (e undoneError) Error() string { return string(e) }

func (r *Reconciler) waiting(service *types.Service, instance string) error {
	r.logger.Info("Not creating an instance yet: the old container may still be running",
		log.Str("service", service.Name),
		log.Str("instance", instance))
	return undoneError("not creating an instance yet, because an old container may still be running")
}

func cannotTell(service *types.Service) error {
	return undoneError(fmt.Sprintf("can't tell whether all its instances are running, so none of them is changed. If this doesn't end by itself, take the service down with: rune stop %s -n %s",
		service.Name, service.Namespace))
}

// ensureStatelessInstances reconciles a service whose replicas have no stable
// identity, through the update planner (RUNE-042 Phase 4).
//
// Before this, the loop deleted EVERY incompatible instance and then created
// replacements — which is why a template change took the whole service down
// at once. Now each instance is classified, the planner decides what may
// happen this tick within the availability budget, and this function only
// executes that decision.
//
// Scale-down is part of the same decision (the planner returns excess
// retirements), so there is no separate scale-down pass to fight the surge.
func (r *Reconciler) ensureStatelessInstances(ctx context.Context, service *types.Service, instanceData *ServiceInstanceData, createsBlocked bool) error {
	views, err := r.classifyInstances(ctx, service, instanceData)
	if err != nil {
		// It may be one on its way out that nothing is known about.
		r.reapStuckTerminating(ctx, service, instanceData, true)
		return err
	}
	// Two of its instances would share a volume or a port. The plan counts one
	// that is being torn down as gone.
	exclusive := !service.IsSurgeCapable() ||
		slices.ContainsFunc(views, func(v instanceView) bool { return v.Class == instancectl.CompatUnknown })
	oldMayRun := exclusive && (orphanMayRun(service, instanceData, "") ||
		slices.ContainsFunc(views, func(v instanceView) bool { return v.Terminating }))
	stale := r.pickStale(service, views, createsBlocked)
	plan := planUpdate(updateInput{
		Scale:          service.Scale,
		Params:         service.ResolveUpdateParams(),
		Instances:      views,
		Now:            time.Now(),
		CreatesBlocked: createsBlocked,
	})

	// 1. Retire, oldest/least-valuable first as the planner ordered them.
	//
	// Withdraw the whole set from the dataplane in one publish first, and
	// take ONE shared drain window for all of them (RUNE-042 §4). Retiring
	// serially would pay a full drain per instance — 8 × (5s drain + up to
	// 10s stop) ≈ two minutes of one of only four reconcile workers for a
	// `recreate` deploy or a wide scale-down, during which this service
	// creates nothing and other services wait. The per-instance
	// teardowns below then see Terminating and skip their own
	// drains.
	for _, inst := range plan.Retire { // before any is stopped
		r.recordFailure(ctx, service, inst)
	}
	if len(plan.Retire) > 1 {
		r.instanceController.WithdrawServiceInstances(ctx, service, plan.Retire)
	}
	for _, inst := range plan.Retire {
		r.logger.Info("Retiring instance",
			log.Str("service", service.Name),
			log.Str("instance", inst.Name),
			log.Str("reason", plan.Reason))
		r.emitService(ctx, service, types.EventLevelInfo, eventInstanceRetired,
			fmt.Sprintf("retired %s: %s", inst.Name, plan.Reason))
		r.healthController.RemoveInstance(inst.ID)
		oldMayRun = r.retire(ctx, inst, exclusive) || oldMayRun
	}

	// 2. Repair broken instances — unbudgeted, because they serve nobody.
	retired := make(map[string]bool, len(plan.Retire))
	for _, inst := range plan.Retire {
		retired[inst.ID] = true
	}
	for _, inst := range plan.Repair {
		r.logger.Info("Replacing broken instance",
			log.Str("service", service.Name),
			log.Str("instance", inst.Name))
		oldMayRun = r.endBroken(ctx, service, inst, exclusive) || oldMayRun
	}

	// 3. Reconcile the survivors in place (health monitoring, env drift,
	//    generation stamp). UpdateInstance leaves outdated instances alone —
	//    their replacement is the planner's call, made above.
	var undone error
	taken := make(map[string]bool, len(views))
	for i := range views {
		inst := views[i].Instance
		if retired[inst.ID] || views[i].Class == instancectl.CompatBroken ||
			views[i].Terminating { // step 4 replaces it
			continue
		}
		if oldMayRun && neverStarted(inst) {
			undone = r.waiting(service, inst.Name)
			continue
		}
		if err := r.reconcileExistingInstance(ctx, service, inst); err != nil {
			r.logger.Error("Failed to reconcile existing instance",
				log.Str("service", service.Name),
				log.Str("instance", inst.Name),
				log.Err(err))
			// Continue with other instances
		}
		taken[inst.Name] = true
	}

	// 4. Create what the plan allows: replacements for retired/broken
	//    instances plus any shortfall against the desired scale. Ordinal is
	//    not meaningful for a stateless service (no per-replica volume
	//    binding); pass the running index so the field is populated
	//    deterministically.
	total := len(plan.Repair) + plan.Create
	// A replacement takes the name over, and with it the restart count. Looked
	// up now, as a restart can have ended since this pass began.
	var restarted []string
	if total > 0 {
		var paused []pausedSlot
		restarted, paused = r.restartedNames(ctx, service)
		// One can have its replacement already, if moving a record's times
		// back from after now failed to be stored.
		restarted = slices.DeleteFunc(restarted, func(name string) bool { return taken[name] })
		for _, p := range paused {
			taken[p.Name] = true // a new instance doesn't take the name over
		}
		if len(paused) > 0 {
			// A paused slot keeps its place from a new name, not from a
			// restarted one: after a scale down, those can be all it needs.
			total = max(min(total, len(restarted)), total-len(paused))
			if hold := r.holdPaused(service, paused); undone == nil {
				undone = hold
			}
		}
	}
	if createsBlocked && total > len(restarted) {
		r.logger.Info("Holding instance creation; dependencies not ready",
			log.Str("service", service.Name),
			log.Int("would_create", total-len(restarted)))
		total = len(restarted)
	}
	if oldMayRun && total > 0 {
		undone = r.waiting(service, "")
		total = 0
	}
	for i := 0; i < total; i++ {
		instanceName := ""
		if len(restarted) > 0 {
			instanceName, restarted = restarted[0], restarted[1:]
		} else {
			instanceName = generateHashInstanceName(service, taken)
		}
		taken[instanceName] = true
		r.logger.Info("creating new instance", log.Json("instanceName", instanceName))
		if err := r.createNewInstance(ctx, service, instanceName, len(taken)-1); err != nil {
			r.logger.Error("Failed to create new instance",
				log.Str("service", service.Name),
				log.Str("instance", instanceName),
				log.Err(err))
			// Continue with other instances
		}
	}

	// 5. Finish teardowns that were abandoned mid-flight. Last, because each
	//    can take as long as a container takes to stop, and the plan doesn't
	//    count on these instances anyway.
	r.reapStuckTerminating(ctx, service, instanceData, exclusive)

	if stale != nil && undone == nil && total+len(plan.Retire) == 0 {
		return r.replaceStale(ctx, service, stale, generateHashInstanceName(service, taken), stale.Instance.Ordinal)
	}
	return undone
}

// recordFailure records how an instance ended that is about to be removed, if
// it did by itself. One of another service, with the same name, says nothing
// about this one.
func (r *Reconciler) recordFailure(ctx context.Context, service *types.Service, inst *types.Instance) {
	if inst.ServiceID == service.ID {
		r.instanceController.RecordFailure(ctx, inst)
	}
}

// classifyInstances classifies the service's instances, once per reconcile:
// each classification hits the runner. It fails if the runner can't say whether
// one of them runs: without that, any change could replace or add too many.
// At scale 0 they all go in any case.
func (r *Reconciler) classifyInstances(ctx context.Context, service *types.Service, instanceData *ServiceInstanceData) ([]instanceView, error) {
	params := service.ResolveUpdateParams()
	now := time.Now()

	views := make([]instanceView, 0, len(instanceData.Instances))
	left := instanceData.Instances[:0]
	for i := range instanceData.Instances {
		inst := &instanceData.Instances[i]
		verdict := r.classify(ctx, service, inst, instanceData)
		if verdict.Class == instancectl.CompatGone {
			continue
		}
		left = append(left, *inst)
		inst = &left[len(left)-1]
		if verdict.Class == instancectl.CompatUnknown && service.Scale > 0 {
			// Those not looked at yet stay, for reapStuckTerminating.
			instanceData.Instances = append(left, instanceData.Instances[i+1:]...)
			r.logger.Warn("Leaving the instances as they are: the runner doesn't say whether one is running",
				log.Str("service", service.Name),
				log.Str("instance", inst.Name),
				log.Str("reason", verdict.Reason))
			return nil, cannotTell(service)
		}
		v := newInstanceView(inst, verdict.Class, params.MinReady, now)
		v.Reason = verdict.Reason
		switch verdict.Class {
		case instancectl.CompatOK:
			r.logHeldBack(service, inst, verdict.Reason)
		case instancectl.CompatStale: // takeStale decides
		default:
			r.logHeldBack(service, inst, "")
		}
		if verdict.Class != instancectl.CompatOK {
			r.logger.Debug("Instance classified",
				log.Str("service", service.Name),
				log.Str("instance", inst.Name),
				log.Str("class", classNames[verdict.Class]),
				log.Str("reason", verdict.Reason))
		}
		views = append(views, v)
	}
	instanceData.Instances = left // views[i] is of Instances[i]
	r.wakeWhenAvailable(service, views)
	return views, nil
}

// wakeWhenAvailable reconciles the service again when the first of its
// instances leaves its minimum-ready window: updates and repairs wait for
// that, and nothing writes to the store when it happens. Once the window has
// ended AvailableAt is zero, so the pass it wakes sets no wake for it.
func (r *Reconciler) wakeWhenAvailable(service *types.Service, views []instanceView) {
	var next time.Time
	for _, v := range views {
		if v.Class != instancectl.CompatBroken && !v.Terminating &&
			!v.AvailableAt.IsZero() && (next.IsZero() || v.AvailableAt.Before(next)) {
			next = v.AvailableAt
		}
	}
	if !next.IsZero() && r.queue != nil {
		r.queue.AddAfter(serviceKey(service), time.Until(next))
	}
}

// classify falls back on the runner's list for a container that the runner
// can't inspect. Only for one that has ended: if it's listed as running, the
// runner may be about to go away, and nothing should be torn down then.
func (r *Reconciler) classify(ctx context.Context, service *types.Service, inst *types.Instance, data *ServiceInstanceData) instancectl.CompatVerdict {
	v := r.instanceController.ClassifyInstance(ctx, inst, service)
	if v.Class == instancectl.CompatUnknown && data.Ended[inst.ID] {
		return instancectl.CompatVerdict{Class: instancectl.CompatBroken, Reason: "its container has ended; " + v.Reason}
	}
	data.Unclear = data.Unclear || (v.Class == instancectl.CompatUnknown && service.Scale > 0)
	return v
}

// classNames renders a instancectl.CompatClass for logs.
var classNames = map[instancectl.CompatClass]string{
	instancectl.CompatOK:       "ok",
	instancectl.CompatBroken:   "broken",
	instancectl.CompatOutdated: "outdated",
	instancectl.CompatStale:    "stale",
	instancectl.CompatUnknown:  "unknown",
	instancectl.CompatStopping: "stopping",
	instancectl.CompatGone:     "gone",
}

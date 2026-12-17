// bringing instance counts to desired: stateful ordinals,
// stateless slots, and update planning.

package reconciler

import (
	"context"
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

	views := r.classifyInstances(ctx, service, instanceData)
	stale := r.pickStale(service, views, createsBlocked)
	var restarted []string
	if createsBlocked {
		restarted = r.restartedNames(ctx, service)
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
			r.logWaiting(service, instanceName)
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
	return nil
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
		default:
			r.logger.Info("Instance incompatible, will recreate",
				log.Str("service", service.Name),
				log.Str("instance", name),
				log.Str("reason", views[j].Reason))
			// Always remove the old instance from health monitoring
			// (regardless of current service.Health configuration)
			r.healthController.RemoveInstance(inst.ID)
			oldMayRun = r.retire(ctx, inst, true) || oldMayRun
		}
	}
	return nil, oldMayRun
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

func (r *Reconciler) logWaiting(service *types.Service, instance string) {
	r.logger.Info("Not creating an instance yet: the old container may still be running",
		log.Str("service", service.Name),
		log.Str("instance", instance))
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
	views := r.classifyInstances(ctx, service, instanceData)
	// Two of its instances would share a volume or a port. The plan counts one
	// that is being torn down as gone.
	exclusive := !service.IsSurgeCapable()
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
	if plan.Holding && r.queue != nil {
		// Crossing minReady changes availability without a store event.
		// Wake for the first such transition; recompute against live state then.
		var next time.Time
		for _, v := range views {
			if v.Class != instancectl.CompatBroken && !v.Terminating &&
				!v.AvailableAt.IsZero() && (next.IsZero() || v.AvailableAt.Before(next)) {
				next = v.AvailableAt
			}
		}
		if !next.IsZero() {
			r.queue.AddAfter(service.Namespace+"/"+service.Name, time.Until(next))
		}
	}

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
		r.healthController.RemoveInstance(inst.ID)
		oldMayRun = r.retire(ctx, inst, exclusive) || oldMayRun
	}

	// 3. Reconcile the survivors in place (health monitoring, env drift,
	//    generation stamp). UpdateInstance leaves outdated instances alone —
	//    their replacement is the planner's call, made above.
	taken := make(map[string]bool, len(views))
	for i := range views {
		inst := views[i].Instance
		if retired[inst.ID] || views[i].Class == instancectl.CompatBroken ||
			views[i].Terminating || // step 4 replaces it
			(oldMayRun && neverStarted(inst)) {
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
		restarted = r.restartedNames(ctx, service)
	}
	if createsBlocked && total > len(restarted) {
		r.logger.Info("Holding instance creation; dependencies not ready",
			log.Str("service", service.Name),
			log.Int("would_create", total-len(restarted)))
		total = len(restarted)
	}
	if oldMayRun && total > 0 {
		r.logWaiting(service, "")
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

	if stale != nil && total+len(plan.Retire) == 0 {
		return r.replaceStale(ctx, service, stale, generateHashInstanceName(service, taken), stale.Instance.Ordinal)
	}
	return nil
}

// classifyInstances classifies the service's instances, once per reconcile:
// each classification hits the runner.
func (r *Reconciler) classifyInstances(ctx context.Context, service *types.Service, instanceData *ServiceInstanceData) []instanceView {
	params := service.ResolveUpdateParams()
	now := time.Now()

	views := make([]instanceView, 0, len(instanceData.Instances))
	for i := range instanceData.Instances {
		inst := &instanceData.Instances[i]
		verdict := r.instanceController.ClassifyInstance(ctx, inst, service)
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
	return views
}

// classNames renders a instancectl.CompatClass for logs.
var classNames = map[instancectl.CompatClass]string{
	instancectl.CompatOK:       "ok",
	instancectl.CompatBroken:   "broken",
	instancectl.CompatOutdated: "outdated",
	instancectl.CompatStale:    "stale",
}

package reconciler

import (
	"context"
	"errors"
	"fmt"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/types"
)

// takeStale picks the stale instance this pass may replace, nil for none,
// and marks every stale one OK for whatever the caller does next. The caller
// replaces it only if the pass changed nothing else.
//
// They are replaced outside the update planner because this is not an
// update: nobody asked for it, and the service runs the same version
// throughout. So one goes at a time, whatever the update strategy, and only
// while every instance that isn't stale is up to date and serving. A
// replacement that does not come up then costs one instance and stops the
// rest from following.
//
// Unready ones go first, and wait only for the others to have started. The
// stale setting may be why they are unready, and others may be waiting for
// them: the rest of a cluster whose members look each other up, or the old
// instances of an update.
func takeStale(views []instanceView) *instanceView {
	var pick *instanceView
	started, serving := true, true
	for i := range views {
		v := &views[i]
		stale := v.Class == instancectl.CompatStale
		if stale {
			v.Class = instancectl.CompatOK
		}
		if stale && !v.Terminating {
			if pick == nil || (pick.Ready && !v.Ready) {
				pick = v
			}
			continue
		}
		started = started && v.Started
		serving = serving && v.Class == instancectl.CompatOK && v.serving()
	}
	if pick == nil || !started || (pick.Ready && !serving) {
		return nil
	}
	return pick
}

// replaceStale recreates one stale instance under name. There is no extra
// copy to bridge the gap, as some services cannot run one, so the
// replacement must not depend on more than it has to: it uses the image the
// node already has. That is the version that was running, unless somebody
// has pulled or built a newer one under the same tag since.
func (r *Reconciler) replaceStale(ctx context.Context, service *types.Service, v *instanceView, name string, ordinal int) error {
	inst := v.Instance
	if wait := r.takeRepairTurn(ctx, service); wait != "" {
		r.logHeldBack(service, inst, v.Reason+"; "+wait)
		return nil
	}
	kept := false
	defer func() { r.repairs.replaced(service, !kept) }()

	r.logger.Info("Replacing instance with stale settings",
		log.Str("service", service.Name),
		log.Str("instance", inst.Name),
		log.Str("reason", v.Reason))
	r.healthController.RemoveInstance(inst.ID)
	err := r.instanceController.TryDeleteInstance(ctx, inst)
	if errors.Is(err, instancectl.ErrInstanceKept) {
		// It may still be running, and a second container could write to the
		// same volume. Nobody asked for this, so keep what there is.
		kept = true
		r.logHeldBack(service, inst, v.Reason+"; "+err.Error())
		if service.Health != nil {
			return r.healthController.AddInstance(service, inst)
		}
		return nil
	}
	r.repairs.tornDown(service)
	if err != nil {
		r.logger.Error("Failed to retire instance",
			log.Str("instance", inst.ID), log.Err(err))
	}
	r.logHeldBack(service, inst, "")
	r.emitService(ctx, service, types.EventLevelInfo, eventInstanceRetired,
		fmt.Sprintf("retired %s: %s", inst.Name, v.Reason))
	local := *service
	if local.ImagePull != types.ImagePullNever {
		local.ImagePull = types.ImagePullMissing
	}
	return r.createNewInstance(ctx, &local, name, ordinal)
}

// slotOf is the slot a stateful service's instance fills. Its name says so;
// instances from before Ordinal was recorded all have 0 there.
func slotOf(service *types.Service, inst *types.Instance) int {
	for i := range service.Scale {
		if inst.Name == generateInstanceName(service, i) {
			return i
		}
	}
	return inst.Ordinal
}

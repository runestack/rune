package reconciler

import (
	"context"
	"fmt"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/types"
)

// takeStale picks the stale instance this pass may replace, nil for none,
// and marks every stale one OK for whatever the caller does next.
//
// They are replaced outside the update planner because this is not an
// update: nobody asked for it, and the service runs the same version
// throughout. So one goes at a time, whatever the update strategy, and only
// while the service is at its scale with nothing else changing and every
// instance that isn't stale serving. A replacement that does not come up
// then costs one instance and stops the rest from following.
//
// Unready ones go first, and wait only for the others to be running. The
// stale setting may be why they are unready, and in a cluster whose members
// cannot look each other up, the first replacement may not become ready
// until the rest are replaced too.
func takeStale(views []instanceView, scale int) *instanceView {
	var pick *instanceView
	running, serving := len(views) == scale, true
	for i := range views {
		v := &views[i]
		if v.Class == instancectl.CompatStale && !v.Terminating {
			if pick == nil || (pick.Ready && !v.Ready) {
				pick = v
			}
			continue
		}
		running = running && v.Class == instancectl.CompatOK && v.routed()
		serving = serving && v.serving()
	}
	for i := range views {
		if views[i].Class == instancectl.CompatStale {
			views[i].Class = instancectl.CompatOK
		}
	}
	if pick == nil || !running || (pick.Ready && !serving) {
		return nil
	}
	return pick
}

// replaceStale recreates one stale instance under name. There is no extra
// copy to bridge the gap, as some services cannot run one, so the
// replacement must not depend on more than it has to: it uses the image the
// node already has. That also keeps it on the version that was running,
// when a tag has moved since.
func (r *Reconciler) replaceStale(ctx context.Context, service *types.Service, v *instanceView, name string, ordinal int) error {
	inst := v.Instance
	r.logger.Info("Replacing instance with stale settings",
		log.Str("service", service.Name),
		log.Str("instance", inst.Name),
		log.Str("reason", v.Reason))
	r.emitService(ctx, service, types.EventLevelInfo, eventInstanceRetired,
		fmt.Sprintf("retired %s: %s", inst.Name, v.Reason))
	r.healthController.RemoveInstance(inst.ID)
	if err := r.instanceController.DeleteInstance(ctx, inst); err != nil {
		return fmt.Errorf("failed to retire instance %s: %w", inst.Name, err)
	}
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

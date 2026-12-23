package releasectl

import (
	"context"
	"errors"

	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// findOtherUsers sets a conflict on each volume that the plan deletes though a
// service that isn't part of the plan mounts it. BuildPlan sees only the
// services of the cast.
func (c *Controller) findOtherUsers(ctx context.Context, plan *release.Plan) error {
	planned := map[types.OwnerRef]bool{}
	var pruned []*release.PlannedChange
	for i := range plan.Changes {
		ch := &plan.Changes[i]
		planned[ch.Ref] = true
		if ch.Action == release.ActionPrune && ch.Ref.ResourceType == types.ResourceTypeVolume && ch.Conflict == nil {
			pruned = append(pruned, ch)
		}
	}
	if len(pruned) == 0 {
		return nil
	}
	services, err := c.orch.ListServices(ctx, "")
	if err != nil {
		return err
	}
	for _, ch := range pruned {
		v, err := c.volumes.Get(ctx, ch.Ref.Namespace, ch.Ref.Name)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if v.Kept != nil {
			continue // no prune deletes it
		}
		for _, svc := range services {
			ref := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: svc.Namespace, Name: svc.Name}
			if !planned[ref] && !beingDeleted(svc) && needs(svc, v) {
				ch.Conflict = release.VolumeNeeded(v.OwnedBy, c.userName(ctx, svc, ref))
				break
			}
		}
	}
	return nil
}

// needs reports whether svc mounts v, also while it is paused: it comes back for
// its data.
func needs(svc *types.Service, v *types.Volume) bool {
	for _, m := range svc.Volumes {
		if m.Claim == nil {
			continue
		}
		if namespace, name := m.Claim.Volume(svc.Namespace); types.NS(namespace) == types.NS(v.Namespace) && name == v.Name {
			return true
		}
	}
	return types.NS(svc.Namespace) == types.NS(v.Namespace) && svc.TemplateAtAnyScale(v.Name) != nil
}

// userName names the service and its release, if the caller may read it.
func (c *Controller) userName(ctx context.Context, svc *types.Service, ref types.OwnerRef) string {
	if c.admission.AdmitReleaseReads(ctx, []release.PlannedChange{{Ref: ref, Action: release.ActionUpdate}}) != nil {
		return "a service that you may not see"
	}
	name := "service " + ref.Namespace + "/" + ref.Name
	if svc.Metadata != nil && svc.Metadata.OwnedBy != nil {
		name += " of release " + release.OwnerName(svc.Metadata.OwnedBy)
	}
	return name
}

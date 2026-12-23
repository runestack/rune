package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// findOtherUsers looks for services that aren't part of the plan, but need a
// volume that the plan deletes: a conflict if the release declares the volume. One
// that a deleted service made stays, so that is a note. BuildPlan sees only the
// services of the cast.
func (c *Controller) findOtherUsers(ctx context.Context, plan *release.Plan) error {
	planned := map[types.OwnerRef]bool{}
	var volumes, makers []*release.PlannedChange
	for i := range plan.Changes {
		ch := &plan.Changes[i]
		planned[ch.Ref] = true
		switch {
		case ch.Action != release.ActionPrune || ch.Conflict != nil:
		case ch.Ref.ResourceType == types.ResourceTypeVolume:
			volumes = append(volumes, ch)
		case ch.Ref.ResourceType == types.ResourceTypeService:
			makers = append(makers, ch)
		}
	}
	if len(volumes)+len(makers) == 0 {
		return nil
	}
	services, err := c.allServices(ctx)
	if err != nil {
		return err
	}
	for _, ch := range volumes {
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
		if user := c.neededBy(ctx, v, services, planned); user != "" {
			ch.Conflict = release.VolumeNeeded(v.OwnedBy, user)
		}
	}
	return c.noteNeeded(ctx, plan, makers, services, planned)
}

// noteNeeded notes on each service that the plan deletes which of its volumes
// stay, as another service needs them.
func (c *Controller) noteNeeded(ctx context.Context, plan *release.Plan, makers []*release.PlannedChange, services []*types.Service, planned map[types.OwnerRef]bool) error {
	for _, ch := range makers {
		vols, err := c.listVolumes(ctx, ch.Ref.Namespace)
		if err != nil {
			return err
		}
		for _, v := range vols {
			// One that still has the release's stamp goes back to the service first.
			goes := v.OwnerService == ch.Ref.Namespace+"/"+ch.Ref.Name && (v.OwnedBy == nil || v.OwnedBy.IsRelease(plan.Release, plan.Namespace))
			if v.Kept != nil || !goes || !c.mayRead(ctx, refOf(v)) {
				continue
			}
			if user := c.neededBy(ctx, v, services, planned); user != "" {
				ch.Notes = append(ch.Notes, fmt.Sprintf("volume %s stays: %s needs it", v, user))
			}
		}
	}
	return nil
}

func (c *Controller) allServices(ctx context.Context) ([]*types.Service, error) {
	services, err := c.orch.ListServices(ctx, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return services, err
}

// neededBy names a service that needs v and isn't in besides, or returns "".
func (c *Controller) neededBy(ctx context.Context, v *types.Volume, services []*types.Service, besides map[types.OwnerRef]bool) string {
	for _, svc := range services {
		ref := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: svc.Namespace, Name: svc.Name}
		if !besides[ref] && svc.NeedsVolume(v) {
			return c.userName(ctx, svc, ref)
		}
	}
	return ""
}

// refuseIfNeeded refuses to delete rel if services that stay need its volumes.
func (c *Controller) refuseIfNeeded(ctx context.Context, rel *types.Release, vols []*types.Volume) error {
	services, err := c.allServices(ctx)
	if err != nil {
		return err
	}
	ours := rel.Cleanup()
	goes, makers := map[types.OwnerRef]bool{}, map[string]bool{}
	for _, svc := range services {
		ref := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: svc.Namespace, Name: svc.Name}
		if slices.Contains(ours, ref) && svc.Metadata != nil && svc.Metadata.OwnedBy.IsRelease(rel.Name, rel.Namespace) {
			goes[ref], makers[ref.Namespace+"/"+ref.Name] = true, true
		}
	}
	var needed []string
	for _, v := range vols {
		if v.Kept != nil || !slices.Contains(ours, refOf(v)) && !makers[v.OwnerService] {
			continue // it stays anyway
		}
		if user := c.neededBy(ctx, v, services, goes); user != "" {
			needed = append(needed, fmt.Sprintf("%s needs volume %s", user, v))
		}
	}
	if len(needed) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s. Delete the release with --keep-volumes, or delete what needs them first",
		types.ErrVolumesNeeded, strings.Join(needed, "; "))
}

// keepIfNeeded marks the volume as kept if a service needs it, which can have
// come after the plan was checked.
func (a *applier) keepIfNeeded(ctx context.Context, ref types.OwnerRef) (bool, error) {
	// A full disk can hold up the delete for a long time, so wait before looking.
	if err := store.DiskGuardOf(a.c.store).AwaitWrite(ctx); err != nil {
		return false, err
	}
	v, err := a.c.volumes.Get(ctx, ref.Namespace, ref.Name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if v.Kept != nil || !a.ours(v.OwnedBy) {
		return false, nil // the delete sees to that
	}
	services, err := a.c.allServices(ctx)
	if err != nil {
		return false, err
	}
	user := a.c.neededBy(ctx, v, services, nil)
	if user == "" {
		return false, nil
	}
	if v, err = a.c.volumes.KeepNeeded(ctx, ref.Namespace, ref.Name); err != nil {
		return false, err
	}
	a.spared = append(a.spared, v)
	a.note(ref, user+" needs it")
	return true, nil
}

// userName names the service and its release, if the caller may read it.
func (c *Controller) userName(ctx context.Context, svc *types.Service, ref types.OwnerRef) string {
	if !c.mayRead(ctx, ref) {
		return "a service that you may not see"
	}
	name := "service " + ref.Namespace + "/" + ref.Name
	if svc.Metadata != nil && svc.Metadata.OwnedBy != nil {
		name += " of release " + release.OwnerName(svc.Metadata.OwnedBy)
	}
	return name
}

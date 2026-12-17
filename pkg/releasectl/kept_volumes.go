package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// listVolumes is VolumeRepo.List, but a namespace without volumes is no error.
func (c *Controller) listVolumes(ctx context.Context, namespace string) ([]*types.Volume, error) {
	vols, err := c.volumes.List(ctx, namespace)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the volumes in %s: %w", namespace, err)
	}
	return vols, nil
}

// volumesOf returns the volumes of rel: those it declared, and those its services
// made from a claimTemplate. It finds the services by their stamp too, as rel
// no longer owns any once it is deleted, while they may still be going. Those
// are in more.
func (c *Controller) volumesOf(ctx context.Context, rel *types.Release) (vols []*types.Volume, more []types.OwnerRef, err error) {
	declared, makers, namespaces := map[string]bool{}, map[string]bool{}, map[string]bool{rel.Namespace: true}
	for _, ref := range rel.Owns {
		switch ref.ResourceType {
		case types.ResourceTypeVolume:
			declared[ref.Namespace+"/"+ref.Name] = true
		case types.ResourceTypeService:
			makers[ref.Namespace+"/"+ref.Name] = true
		default:
			continue
		}
		namespaces[ref.Namespace] = true
	}
	if more, err = c.addStamped(ctx, rel, makers, namespaces); err != nil {
		return nil, nil, err
	}

	for ns := range namespaces {
		all, err := c.listVolumes(ctx, ns)
		if err != nil {
			return nil, nil, err
		}
		for _, v := range all {
			ours := v.OwnedBy.IsRelease(rel.Name, rel.Namespace) || (v.OwnedBy == nil && declared[v.String()])
			if ours || makers[v.OwnerService] {
				vols = append(vols, v)
			}
		}
	}
	slices.SortFunc(vols, func(a, b *types.Volume) int { return strings.Compare(a.String(), b.String()) })
	return vols, more, nil
}

// addStamped goes by the stamps of all services: makers gets whether rel made
// the service, and namespaces where those are. It returns rel's services that
// weren't in makers.
func (c *Controller) addStamped(ctx context.Context, rel *types.Release, makers, namespaces map[string]bool) (more []types.OwnerRef, err error) {
	services, err := c.orch.ListServices(ctx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	for _, s := range services {
		if s.Metadata == nil || s.Metadata.OwnedBy == nil {
			continue
		}
		// One that another release has taken over brought its volumes along.
		ours := s.Metadata.OwnedBy.IsRelease(rel.Name, rel.Namespace)
		if ours && !makers[s.Namespace+"/"+s.Name] {
			more = append(more, types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: s.Namespace, Name: s.Name})
			namespaces[s.Namespace] = true
		}
		makers[s.Namespace+"/"+s.Name] = ours
	}
	return more, nil
}

// keep marks vols as kept on purpose, and returns those that still exist.
func (c *Controller) keep(ctx context.Context, vols []*types.Volume) ([]*types.Volume, error) {
	var out []*types.Volume
	for _, v := range vols {
		stored, err := c.volumes.Keep(ctx, v.Namespace, v.Name)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("keep volume %s: %w", v, err)
		}
		out = append(out, stored)
	}
	return out, nil
}

// keepLeftovers marks the volumes that an earlier service of svc's name left
// behind. svc gets them, data included, so if this cast fails and svc is deleted
// again, they would be destroyed along with it.
func (c *Controller) keepLeftovers(ctx context.Context, svc *types.Service) error {
	if !hasClaimTemplate(svc) {
		return nil
	}
	vols, err := c.listVolumes(ctx, svc.Namespace)
	if err != nil {
		return err
	}
	_, err = c.keep(ctx, slices.DeleteFunc(vols, func(v *types.Volume) bool {
		return v.OwnerService != svc.Namespace+"/"+svc.Name
	}))
	return err
}

// endKeep removes the mark from the volumes that the deployed cast uses. One
// that stays marked is safe, and the next cast gets to it.
func (a *applier) endKeep(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := a.stillHolds(ctx); err != nil {
		a.c.log.Warn("Kept volumes stay marked after the cast", log.Err(err))
		return
	}
	end := func(ref types.OwnerRef, policy types.ReclaimPolicy) {
		if err := a.c.volumes.EndKeep(ctx, ref.Namespace, ref.Name, policy); err != nil && !errors.Is(err, store.ErrNotFound) {
			a.c.log.Warn("Kept volume stays marked after the cast", log.Str("volume", ref.Key()), log.Err(err))
		}
	}
	for _, ref := range refsOf(a.p.Volumes) {
		end(ref, "") // the apply has already put its policy into the mark
	}
	for _, rendered := range a.p.Services {
		svc, err := a.c.orch.GetService(ctx, rendered.Namespace, rendered.Name)
		if err != nil {
			a.c.log.Warn("Kept volumes stay marked after the cast", log.Str("service", rendered.Name), log.Err(err))
			continue
		}
		for _, v := range svc.MountedVolumes() {
			if v.Template != nil {
				end(v.Ref(), v.Template.ReclaimPolicy)
			}
		}
	}
}

func refsOf(vols map[string]*types.Volume) []types.OwnerRef {
	var out []types.OwnerRef
	for _, v := range vols {
		if v != nil {
			out = append(out, types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: v.Namespace, Name: v.Name})
		}
	}
	return out
}

// keptNotes says, by resource key, which volumes of a cast are kept on purpose:
// declared ones, and those its services mount, unless the caller may not read
// them.
func (c *Controller) keptNotes(ctx context.Context, declared []types.OwnerRef, mounts map[string][]types.OwnerRef) map[string][]string {
	mayRead := func(ref types.OwnerRef) bool {
		return c.admission.AdmitReleaseReads(ctx, []release.PlannedChange{{Ref: ref, Action: release.ActionUpdate}}) == nil
	}
	notes := map[string][]string{}
	for _, ref := range declared {
		if since := c.keptSince(ctx, ref); since != "" {
			notes[ref.Key()] = []string{"kept since " + since + "; this cast uses it"}
		}
	}
	for key, refs := range mounts {
		var kept []string
		for _, ref := range refs {
			if slices.Contains(declared, ref) || !mayRead(ref) {
				continue
			}
			if since := c.keptSince(ctx, ref); since != "" {
				kept = append(kept, fmt.Sprintf("%s/%s (since %s)", ref.Namespace, ref.Name, since))
			}
		}
		if len(kept) > 0 {
			notes[key] = []string{"uses volumes that were kept, with their data: " + strings.Join(kept, ", ")}
		}
	}
	return notes
}

// noteKeptPrunes says which volumes the plan would delete, but that stay.
func (c *Controller) noteKeptPrunes(ctx context.Context, plan *release.Plan) {
	if plan == nil {
		return
	}
	for i, ch := range plan.Changes {
		if ch.Action != release.ActionPrune || ch.Ref.ResourceType != types.ResourceTypeVolume {
			continue
		}
		if since := c.keptSince(ctx, ch.Ref); since != "" {
			plan.Changes[i].Notes = append(plan.Changes[i].Notes, "kept since "+since+", so it stays")
		}
	}
}

// keptSince is "" for a volume that isn't kept on purpose, or can't be read.
func (c *Controller) keptSince(ctx context.Context, ref types.OwnerRef) string {
	v, err := c.volumes.Get(ctx, ref.Namespace, ref.Name)
	if err != nil || v.Kept == nil {
		return ""
	}
	return v.Kept.SinceText()
}

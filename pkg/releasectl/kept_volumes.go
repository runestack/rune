package releasectl

import (
	"cmp"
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
			unowned := v.OwnedBy == nil && (declared[v.String()] || makers[v.OwnerService])
			if unowned || v.OwnedBy.IsRelease(rel.Name, rel.Namespace) {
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
// leftover is for VolumeKept.Leftover of those that no release declares.
func (c *Controller) keep(ctx context.Context, vols []*types.Volume, leftover bool) ([]*types.Volume, error) {
	var out []*types.Volume
	for _, v := range vols {
		stored, err := c.volumes.Keep(ctx, v.Namespace, v.Name, leftover && v.OwnedBy == nil)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			if len(out) > 0 {
				return nil, fmt.Errorf("keep volume %s (others are marked as kept now): %w", v, err)
			}
			return nil, fmt.Errorf("keep volume %s: %w", v, err)
		}
		out = append(out, stored)
	}
	return out, nil
}

// keepLeftovers marks the volumes that an earlier service of svc's name left
// behind. svc gets them, data included, so if this cast fails and svc is deleted
// again, they would be destroyed along with it. That goes for one this cast
// declares too, as a rollback takes that back.
func (a *applier) keepLeftovers(ctx context.Context, svc *types.Service) error {
	if !hasClaimTemplate(svc) {
		return nil
	}
	vols, err := a.c.listVolumes(ctx, svc.Namespace)
	if err != nil {
		return err
	}
	_, err = a.c.keep(ctx, slices.DeleteFunc(vols, func(v *types.Volume) bool {
		others := v.OwnedBy != nil && !v.OwnedBy.IsRelease(a.stamp.Release, a.stamp.Namespace)
		return others || v.OwnerService != svc.Namespace+"/"+svc.Name
	}), true)
	return err
}

// endKeep removes the mark from the volumes that the deployed plan uses, after
// which the reclaim policy from the files applies. One that stays marked is
// safe, and the next cast gets to it.
func (a *applier) endKeep(ctx context.Context, plan *release.Plan) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := a.stillHolds(ctx); err != nil {
		a.c.log.Warn("Kept volumes stay marked after the cast", log.Err(err))
		return
	}
	for _, r := range plan.Returned {
		if err := a.giveBackReturned(ctx, r); err != nil {
			a.c.log.Warn("The volume goes with the release until that is deleted", log.Str("volume", r.Volume.Key()), log.Err(err))
		}
	}
	// Only what the plan names: the caller's rights were checked for that, and
	// not for the rest of the payload.
	for _, ch := range plan.Changes {
		var err error
		switch {
		case ch.Action == release.ActionPrune:
		case ch.Ref.ResourceType == types.ResourceTypeVolume:
			// The apply has already put the file's policy into the mark.
			err = a.endKeepOf(ctx, ch.Ref.Namespace, ch.Ref.Name, nil)
		case ch.Ref.ResourceType == types.ResourceTypeService:
			err = a.endKeepOfService(ctx, ch.Ref)
		}
		if err != nil {
			a.c.log.Warn("Kept volumes stay marked after the cast", log.Str("resource", ch.Ref.Key()), log.Err(err))
		}
	}
}

func (a *applier) giveBackReturned(ctx context.Context, r release.ReturnedVolume) error {
	svc, err := a.c.orch.GetService(ctx, r.Service.Namespace, r.Service.Name)
	if err != nil {
		return err
	}
	v, err := a.c.volumes.Get(ctx, r.Volume.Namespace, r.Volume.Name)
	if err != nil {
		return err
	}
	_, err = a.giveBack(ctx, v, svc, r.Policy)
	return err
}

// endKeepOfService is endKeep for what the service's replicas have from a
// claimTemplate. A service that is being deleted has promised to leave them.
func (a *applier) endKeepOfService(ctx context.Context, ref types.OwnerRef) error {
	svc, err := a.c.orch.GetService(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return err
	}
	if svc.Metadata != nil && svc.Metadata.DeletionTimestamp != nil {
		return nil
	}
	vols, err := a.c.listVolumes(ctx, svc.Namespace)
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range vols {
		tmpl := svc.TemplateFor(v.Name)
		if tmpl == nil {
			continue
		}
		goes, err := a.giveBack(ctx, v, svc, "")
		if err == nil && v.Kept != nil {
			policy := &tmpl.ReclaimPolicy
			if !goes { // then the template doesn't decide on it either
				policy = nil
			}
			err = a.endKeepOf(ctx, v.Namespace, v.Name, policy)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// giveBack lets v go with svc again, which made it and has it from a
// claimTemplate, once no release declares it any more. Otherwise nothing would
// ever delete it. It reports whether v goes with svc. A policy replaces v's own.
func (a *applier) giveBack(ctx context.Context, v *types.Volume, svc *types.Service, policy types.ReclaimPolicy) (bool, error) {
	if v.OwnedBy == nil || v.OwnerService != svc.Namespace+"/"+svc.Name {
		return v.MadeBy(svc.Namespace + "/" + svc.Name), nil
	}
	releases, err := a.c.releases.ListAll(ctx)
	if err != nil {
		return false, err
	}
	ref := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: v.Namespace, Name: v.Name}
	for _, rel := range releases {
		// One that is neither deployed nor deleted may go back to a revision
		// with the volume, which its record doesn't list then.
		settled := rel.Status == types.ReleaseStatusDeployed || rel.Status == types.ReleaseStatusUninstalled ||
			rel.Name == a.stamp.Release && rel.Namespace == a.stamp.Namespace // it is a's to settle
		if v.OwnedBy.IsRelease(rel.Name, rel.Namespace) && (!settled || slices.Contains(rel.Owns, ref)) {
			return false, nil
		}
	}
	next := deepCopy(v)
	next.OwnedBy = nil
	next.ReclaimPolicy = cmp.Or(policy, v.ReclaimPolicy)
	err = a.c.volumes.UpdateIf(ctx, next, func(cur *types.Volume) error {
		if !cur.UpdatedAt.Equal(v.UpdatedAt) {
			return fmt.Errorf("volume %s changed meanwhile", v)
		}
		return nil
	})
	return err == nil, err
}

func (a *applier) endKeepOf(ctx context.Context, namespace, name string, policy *types.ReclaimPolicy) error {
	err := a.c.volumes.EndKeep(ctx, namespace, name, policy)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// giveBackDropped gives the services of rel, which is being deleted, the volumes
// that rel declared for a while and that a failed cast dropped from its record.
// Otherwise nothing would delete them.
func (a *applier) giveBackDropped(ctx context.Context, rel *types.Release) error {
	var errs []error
	for _, ref := range rel.Owns {
		if ref.ResourceType != types.ResourceTypeService {
			continue
		}
		svc, err := a.c.orch.GetService(ctx, ref.Namespace, ref.Name)
		if isAbsent(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if svc.Metadata == nil || !svc.Metadata.OwnedBy.IsRelease(rel.Name, rel.Namespace) {
			continue // it stays, and so do its volumes
		}
		vols, err := a.c.listVolumes(ctx, svc.Namespace)
		errs = append(errs, err)
		for _, v := range vols {
			_, err := a.giveBack(ctx, v, svc, "")
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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

// keptMounts lists, by service key, the kept volumes that services mount. It
// goes by the volumes that exist, as a scale can be any number.
func (c *Controller) keptMounts(ctx context.Context, services map[string]*types.Service) map[string][]types.OwnerRef {
	out := map[string][]types.OwnerRef{}
	for key, svc := range services {
		if svc == nil {
			continue
		}
		vols, err := c.listVolumes(ctx, svc.Namespace)
		if err != nil {
			c.log.Warn("Cannot tell which kept volumes the service uses", log.Str("service", key), log.Err(err))
		}
		for _, v := range vols {
			if v.Kept != nil && svc.TemplateFor(v.Name) != nil {
				out[key] = append(out[key], types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: v.Namespace, Name: v.Name})
			}
		}
		for _, m := range svc.Volumes {
			if m.Claim != nil {
				ns, name := m.Claim.Volume(svc.Namespace)
				out[key] = append(out[key], types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: types.NS(ns), Name: name})
			}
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

// noteReturned says which volumes stay though the release no longer declares
// them.
func noteReturned(plan *release.Plan) {
	if plan == nil {
		return
	}
	for _, r := range plan.Returned {
		note := fmt.Sprintf("volume %s/%s isn't declared any more; it stays, and goes with this service from now on", r.Volume.Namespace, r.Volume.Name)
		if r.Policy != "" {
			note += fmt.Sprintf(", with the claimTemplate's reclaimPolicy, %s", r.Policy)
		}
		for i := range plan.Changes {
			if ch := &plan.Changes[i]; ch.Ref == r.Service {
				ch.Notes = append(ch.Notes, note)
			}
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

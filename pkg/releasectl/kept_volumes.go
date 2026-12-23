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

// keep marks vols as kept, and returns those that still exist. leftover is for
// VolumeKept.Leftover.
func (c *Controller) keep(ctx context.Context, vols []*types.Volume, leftover bool) ([]*types.Volume, error) {
	var out []*types.Volume
	for _, v := range vols {
		stored, err := c.volumes.Keep(ctx, v.Namespace, v.Name, leftover)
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
	asked := map[types.OwnerRef]bool{}
	for _, ch := range plan.Changes {
		for _, ref := range ch.EndsKeep {
			asked[ref] = true
		}
	}
	for _, ch := range plan.Changes {
		var err error
		switch {
		case ch.Action == release.ActionPrune:
		case ch.Ref.ResourceType == types.ResourceTypeVolume:
			// The apply has already put the file's policy into the mark.
			var ended *types.VolumeKept
			ended, err = a.endKeepOf(ctx, ch.Ref, asked, nil)
			if ended == nil && err == nil {
				err = a.noteStays(ctx, ch.Ref)
			}
			a.noteFound(ch.Ref, ch.Ref, ended)
		case ch.Ref.ResourceType == types.ResourceTypeService:
			err = a.endKeepOfService(ctx, ch.Ref, asked)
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
	if svc.TemplateAtAnyScale(v.Name) != nil {
		if v, err = a.c.volumes.SetMaker(ctx, v.Namespace, v.Name, svc.Namespace+"/"+svc.Name); err != nil {
			return err
		}
	}
	_, err = a.giveBack(ctx, v, svc)
	return err
}

// noteFound notes on change that volume had data from before, unless the plan
// could say so already: this cast has marked it, and ended has that mark.
func (a *applier) noteFound(change, volume types.OwnerRef, ended *types.VolumeKept) {
	if ended == nil || ended.Since.Before(a.started) {
		return
	}
	note := fmt.Sprintf("volume %s/%s had data from before, so it stays when the volume is deleted: reclaimPolicy retain", volume.Namespace, volume.Name)
	if ended.ReclaimPolicy == types.ReclaimPolicyDelete {
		note = fmt.Sprintf("volume %s/%s had data from before; its reclaimPolicy, delete, applies to that too from now on", volume.Namespace, volume.Name)
	}
	a.note(change, note)
}

// noteStays notes that the volume found old storage during this cast.
func (a *applier) noteStays(ctx context.Context, volume types.OwnerRef) error {
	v, err := a.c.volumes.Get(ctx, volume.Namespace, volume.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err == nil && v.Kept != nil && v.Kept.Stays() && !v.Kept.Since.Before(a.started) {
		a.note(volume, "it had data from before, "+staysUntil)
	}
	return err
}

// staysUntil says how a mark ends that no cast does (VolumeKept.Stays).
const staysUntil = "so it stays, though its reclaimPolicy is delete, until you delete it with 'rune volume delete' or set the policy to retain"

func (a *applier) note(change types.OwnerRef, note string) {
	if a.found == nil {
		a.found = map[string][]string{}
	}
	a.found[change.Key()] = append(a.found[change.Key()], note)
}

// endKeepOfService is endKeep for what the service's replicas have from a
// claimTemplate. A service that is being deleted has promised to leave them.
func (a *applier) endKeepOfService(ctx context.Context, ref types.OwnerRef, asked map[types.OwnerRef]bool) error {
	svc, err := a.c.orch.GetService(ctx, ref.Namespace, ref.Name)
	if err != nil {
		return err
	}
	if beingDeleted(svc) {
		return nil
	}
	vols, err := a.c.listVolumes(ctx, svc.Namespace)
	if err != nil {
		return err
	}
	var errs []error
	ended := map[*types.Volume]*types.VolumeKept{}
	for _, v := range vols {
		tmpl := svc.TemplateFor(v.Name)
		if tmpl == nil {
			continue
		}
		goes, err := a.giveBack(ctx, v, svc)
		if err == nil && v.Kept != nil {
			if !goes { // then the template doesn't decide on it either
				tmpl = nil
			}
			ended[v], err = a.endKeepOf(ctx, refOf(v), asked, tmpl)
			if svc.TemplateFor(v.Name).ReclaimPolicy == types.ReclaimPolicyDelete { // else it stays, as the file says
				a.noteFound(ref, refOf(v), ended[v])
			}
		}
		errs = append(errs, err)
	}
	return errors.Join(append(errs, a.keepIfDeleted(ctx, ref, ended))...)
}

// keepIfDeleted marks the volumes again if the service's deletion began while
// their marks ended: it may have promised to leave them. The teardown gets to
// the volumes only after the containers have stopped.
func (a *applier) keepIfDeleted(ctx context.Context, service types.OwnerRef, ended map[*types.Volume]*types.VolumeKept) error {
	svc, err := a.c.orch.GetService(ctx, service.Namespace, service.Name)
	if err != nil && !isAbsent(err) {
		a.c.log.Warn("Cannot tell whether the service is being deleted, so its volumes stay kept", log.Str("service", service.Key()), log.Err(err))
	}
	if err == nil && !beingDeleted(svc) {
		return nil
	}
	var errs []error
	for v, mark := range ended {
		if mark != nil {
			_, err := a.c.keep(ctx, []*types.Volume{v}, mark.Leftover)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func beingDeleted(svc *types.Service) bool {
	return svc.Metadata != nil && svc.Metadata.DeletionTimestamp != nil
}

// giveBack lets v go with svc again, which made it and has it from a
// claimTemplate, once no release declares it any more. Otherwise nothing would
// ever delete it. It reports whether v goes with svc.
func (a *applier) giveBack(ctx context.Context, v *types.Volume, svc *types.Service) (bool, error) {
	if v.OwnedBy == nil || v.OwnerService != svc.Namespace+"/"+svc.Name {
		return v.MadeBy(svc.Namespace + "/" + svc.Name), nil
	}
	releases, err := a.c.releases.ListAll(ctx)
	if err != nil {
		return false, err
	}
	for _, rel := range releases {
		// One that is neither deployed nor deleted may go back to a revision
		// with the volume, which its record doesn't list then.
		settled := rel.Status == types.ReleaseStatusDeployed || rel.Status == types.ReleaseStatusUninstalled ||
			rel.Name == a.stamp.Release && rel.Namespace == a.stamp.Namespace // it is a's to settle
		if v.OwnedBy.IsRelease(rel.Name, rel.Namespace) && (!settled || slices.Contains(rel.Owns, refOf(v))) {
			return false, nil
		}
	}
	next := deepCopy(v)
	next.OwnedBy = nil
	next.TakeRetain(svc.TemplateAtAnyScale(v.Name))
	err = a.c.volumes.UpdateIf(ctx, next, func(cur *types.Volume) error {
		if !cur.UpdatedAt.Equal(v.UpdatedAt) {
			return fmt.Errorf("volume %s changed meanwhile", v)
		}
		return nil
	})
	return err == nil, err
}

// endKeepOf removes the volume's mark and returns it, unless someone chose to
// keep the volume and the cast wasn't asked about it. tmpl is nil if no
// claimTemplate decides on the volume.
func (a *applier) endKeepOf(ctx context.Context, ref types.OwnerRef, asked map[types.OwnerRef]bool, tmpl *types.VolumeClaimTemplate) (*types.VolumeKept, error) {
	ended, err := a.c.volumes.EndKeep(ctx, ref.Namespace, ref.Name, func(v *types.Volume) bool {
		if !v.Kept.Leftover && !asked[ref] {
			return false
		}
		v.TakeRetain(tmpl)
		return !v.Kept.Stays()
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return ended, err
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
			_, err := a.giveBack(ctx, v, svc)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func refsOf(vols map[string]*types.Volume) []types.OwnerRef {
	var out []types.OwnerRef
	for _, v := range vols {
		if v != nil {
			out = append(out, refOf(v))
		}
	}
	return out
}

func refOf(v *types.Volume) types.OwnerRef {
	return types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: v.Namespace, Name: v.Name}
}

// findEndsKeep fills in EndsKeep of the plan's changes, with the volumes that
// pass filter. A mark that nobody asked for is left out, or a failed cast would
// stand in the way of the next one.
func (c *Controller) findEndsKeep(ctx context.Context, plan *release.Plan, mounts map[string]release.Mounted, filter func(types.OwnerRef) bool) error {
	for i := range plan.Changes {
		ch := &plan.Changes[i]
		var refs []types.OwnerRef
		switch {
		case ch.Action == release.ActionPrune:
		case ch.Ref.ResourceType == types.ResourceTypeVolume:
			refs = []types.OwnerRef{ch.Ref}
		case ch.Ref.ResourceType == types.ResourceTypeService:
			// A claimTemplate makes volumes in the service's namespace only.
			refs = slices.DeleteFunc(slices.Clone(mounts[ch.Ref.Key()].Made), func(ref types.OwnerRef) bool {
				return types.NS(ref.Namespace) != types.NS(ch.Ref.Namespace)
			})
		}
		for _, ref := range refs {
			if !filter(ref) {
				continue
			}
			v, err := c.volumes.Get(ctx, ref.Namespace, ref.Name)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if v.Kept != nil && !v.Kept.Leftover {
				ch.EndsKeep = append(ch.EndsKeep, ref)
			}
		}
		slices.SortFunc(ch.EndsKeep, func(a, b types.OwnerRef) int { return strings.Compare(a.Key(), b.Key()) })
	}
	return nil
}

func (c *Controller) mayRead(ctx context.Context, ref types.OwnerRef) bool {
	return c.admission.AdmitReleaseReads(ctx, []release.PlannedChange{{Ref: ref, Action: release.ActionUpdate}}) == nil
}

// admitEndsKeep checks that the caller may end the marks that the cast ends.
func (c *Controller) admitEndsKeep(ctx context.Context, plan *release.Plan) error {
	var changes []release.PlannedChange
	for _, ch := range plan.Changes {
		for _, ref := range ch.EndsKeep {
			changes = append(changes, release.PlannedChange{Ref: ref, Action: release.ActionUpdate})
		}
	}
	if err := c.admission.AdmitReleaseChanges(ctx, changes); err != nil {
		return fmt.Errorf("this cast uses volumes that are kept, and ends that: %w", err)
	}
	return nil
}

// keptMounts says, by service key, which kept volumes services mount. It goes by
// the volumes that exist, as a scale can be any number.
func (c *Controller) keptMounts(ctx context.Context, services map[string]*types.Service) (map[string]release.Mounted, error) {
	out := map[string]release.Mounted{}
	for key, svc := range services {
		if svc == nil {
			continue
		}
		vols, err := c.listVolumes(ctx, svc.Namespace)
		if err != nil {
			return nil, err
		}
		var mounted release.Mounted
		for _, v := range vols {
			if v.Kept != nil && svc.TemplateFor(v.Name) != nil {
				mounted.Made = append(mounted.Made, refOf(v))
			}
		}
		for _, m := range svc.Volumes {
			if m.Claim != nil {
				ns, name := m.Claim.Volume(svc.Namespace)
				mounted.Claimed = append(mounted.Claimed, types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: types.NS(ns), Name: name})
			}
		}
		out[key] = mounted
	}
	return out, nil
}

func keptNote(k *types.VolumeKept) string {
	if k.Stays() {
		return "kept " + k.Why() + ", " + staysUntil
	}
	return "kept " + k.Why() + "; this cast uses it, so once it is deployed, its reclaimPolicy applies again"
}

// keptNotes says, by resource key, which volumes of a cast are kept: declared
// ones, and those its services mount, unless the caller may not read them.
func (c *Controller) keptNotes(ctx context.Context, declared []types.OwnerRef, mounts map[string]release.Mounted) map[string][]string {
	notes := map[string][]string{}
	for _, ref := range declared {
		if v := c.keptVolume(ctx, ref); v != nil {
			notes[ref.Key()] = []string{keptNote(v.Kept)}
		}
	}
	list := func(refs []types.OwnerRef, policy bool) string {
		var kept []string
		for _, ref := range refs {
			if slices.Contains(declared, ref) || !c.mayRead(ctx, ref) {
				continue
			}
			v := c.keptVolume(ctx, ref)
			if v == nil {
				continue
			}
			about := v.KeptText()
			if policy {
				about += ", reclaimPolicy " + string(cmp.Or(v.OwnReclaimPolicy(), types.ReclaimPolicyRetain))
			}
			kept = append(kept, fmt.Sprintf("%s (%s)", v, about))
		}
		return strings.Join(kept, ", ")
	}
	for key, m := range mounts {
		if made := list(m.Made, true); made != "" {
			notes[key] = append(notes[key], "uses kept volumes, with their data; once this is deployed, their reclaimPolicy applies again: "+made)
		}
		if claimed := list(m.Claimed, false); claimed != "" {
			notes[key] = append(notes[key], "uses volumes that are kept, and stay so: "+claimed)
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
		if v := c.keptVolume(ctx, ch.Ref); v != nil {
			plan.Changes[i].Notes = append(plan.Changes[i].Notes, "kept "+v.Kept.Why()+", so it stays")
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
		if r.Retain {
			note += ", with the claimTemplate's reclaimPolicy, retain"
		}
		for i := range plan.Changes {
			if ch := &plan.Changes[i]; ch.Ref == r.Service {
				ch.Notes = append(ch.Notes, note)
			}
		}
	}
}

// keptVolume is nil for a volume that isn't kept, or can't be read.
func (c *Controller) keptVolume(ctx context.Context, ref types.OwnerRef) *types.Volume {
	v, err := c.volumes.Get(ctx, ref.Namespace, ref.Name)
	if err != nil || v.Kept == nil {
		return nil
	}
	return v
}

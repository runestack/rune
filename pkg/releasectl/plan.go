package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// UninstallOptions tune an uninstall (Decision D4).
type UninstallOptions struct {
	// KeepVolumes marks all volumes of the release as kept on purpose, before
	// anything is deleted.
	KeepVolumes bool
	// OnKept, if set, gets the release's volumes that stay: those marked now, or
	// without KeepVolumes those marked before.
	OnKept func([]*types.Volume)
	// Purge removes the release record entirely instead of soft-marking it
	// uninstalled (the default is a soft tombstone, Decision D4).
	Purge bool
}

// Plan computes the 3-way reconcile plan for a spec WITHOUT applying it — the
// dry-run / diff path behind ReleaseService.Plan. It needs only the desired
// resource refs (not the rendered payloads), so callers can render-lite.
func (c *Controller) Plan(ctx context.Context, spec release.ReleaseSpec) (*release.Plan, error) {
	current, found, err := (&records{repo: c.releases}).Get(ctx, spec.Namespace, spec.Name)
	if err != nil {
		return nil, err
	}
	var prev *types.Release
	if found {
		prev = current
	}
	plan, err := release.BuildPlan(spec.Name, spec.Namespace, spec.Resources, prev, &liveLookup{c: c}, spec.Options)
	if err != nil {
		return nil, err
	}
	// A plan says which resources exist and which release owns them, so
	// previewing one needs read access to everything it names.
	if err := c.admission.AdmitReleaseReads(ctx, plan.Touched()); err != nil {
		return nil, err
	}
	// The cast names the volumes left out here when it refuses to end their marks.
	if err := c.findEndsKeep(ctx, plan, spec.Mounts, func(ref types.OwnerRef) bool { return c.mayRead(ctx, ref) }); err != nil {
		return nil, err
	}
	if err := c.findOtherUsers(ctx, plan); err != nil {
		return nil, err
	}
	var declared []types.OwnerRef
	for _, d := range spec.Resources {
		if d.Ref.ResourceType == types.ResourceTypeVolume {
			declared = append(declared, d.Ref)
		}
	}
	annotatePlan(plan, c.keptNotes(ctx, declared, spec.Mounts))
	c.noteKeptPrunes(ctx, plan)
	noteReturned(plan)
	return plan, nil
}

// Uninstall removes the resources owned by a release in reverse dependency
// order (services → secrets → configmaps → volumes) via the existing prune
// path, then records the outcome.
//
// Soft by default (Decision D4): on success the record is marked uninstalled
// and kept as a tombstone for history/reinstall. opts.Purge hard-deletes the
// record instead. Shared/referenced cluster kinds (StorageClass, Namespace)
// are never deleted (Decision D2) — only the Owns set is pruned.
//
// Volumes that are kept on purpose stay, whether opts asks for it or an earlier
// command did.
func (c *Controller) Uninstall(ctx context.Context, namespace, name string, opts UninstallOptions) error {
	hold, unlock, err := c.locks.acquire(namespace, name, opUninstall, c.castTimeout+c.castGrace)
	if err != nil {
		return err
	}
	defer unlock()
	ctx, cancel := context.WithDeadline(store.WaitForDisk(ctx, nil), hold.Started.Add(c.castTimeout))
	defer cancel()

	rel, err := c.releases.GetByName(ctx, namespace, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("release %s/%s not found: %w", namespace, name, err)
		}
		// Not "not found": a store error worded as one reads as absence to
		// anything matching that text.
		return fmt.Errorf("look up release %s/%s: %w", namespace, name, err)
	}
	c.locks.setRevision(hold, rel.Revision)

	// Admit every prune before touching anything: uninstall deletes what the
	// release owns, so it needs the same delete verbs a direct delete would.
	order := reverseDependencyOrder(rel.Owns)
	prunes := make([]release.PlannedChange, 0, len(order))
	for _, ref := range order {
		if opts.KeepVolumes && ref.ResourceType == types.ResourceTypeVolume {
			continue
		}
		prunes = append(prunes, release.PlannedChange{Ref: ref, Action: release.ActionPrune})
	}
	if err := c.admission.AdmitReleaseChanges(ctx, prunes); err != nil {
		return err
	}
	kept, err := c.keepForUninstall(ctx, rel, opts)
	if err != nil {
		return err
	}

	// Take the record for this uninstall, and mark it so a crash mid-prune is
	// diagnosable. A cast that lost its lock to this uninstall then fails its
	// next write instead of reviving what this one pruned.
	op := uuid.New().String()
	err = c.releases.UpdateFunc(ctx, namespace, name, func(cur *types.Release) error {
		if cur.Revision != rel.Revision {
			return fmt.Errorf("%w: %s/%s moved to revision %d before uninstall of revision %d",
				release.ErrReleaseConflict, namespace, name, cur.Revision, rel.Revision)
		}
		cur.Operation = op
		cur.Status = types.ReleaseStatusUninstalling
		return nil
	})
	if errors.Is(err, repos.ErrNotFound) {
		return fmt.Errorf("%w: %s/%s was deleted during uninstall", release.ErrReleaseConflict, namespace, name)
	}
	if err != nil {
		return fmt.Errorf("mark %s/%s uninstalling: %w", namespace, name, err)
	}

	// Prune in reverse dependency order: services first, volumes last. We reuse
	// the same applier prune path the reconcile loop uses.
	a := &applier{c: c, op: op, keepVolumes: opts.KeepVolumes, stamp: types.OwnedBy{Release: name, Namespace: namespace, Revision: rel.Revision}}
	if err := a.giveBackDropped(ctx, rel); err != nil {
		c.log.Warn("The release may leave volumes behind", log.Str("release", name), log.Err(err))
	}
	for _, ref := range order {
		if opts.KeepVolumes && ref.ResourceType == types.ResourceTypeVolume {
			c.log.Info("keeping volume on uninstall", log.Str("volume", ref.Key()))
			continue
		}
		if err := a.Prune(ctx, ref); err != nil {
			// Leave the release in uninstalling so the operator can retry; surface
			// the first failure.
			return fmt.Errorf("prune %s during uninstall: %w", ref.Key(), err)
		}
	}
	if opts.OnKept != nil {
		opts.OnKept(append(kept, a.spared...))
	}

	if opts.Purge {
		err := c.releases.DeleteIf(ctx, namespace, name, func(cur *types.Release) error {
			if cur.Operation != op {
				return fmt.Errorf("%w: %s/%s was taken over during uninstall", release.ErrReleaseConflict, namespace, name)
			}
			return nil
		})
		if errors.Is(err, repos.ErrNotFound) {
			return fmt.Errorf("%w: %s/%s was deleted during uninstall", release.ErrReleaseConflict, namespace, name)
		}
		if err != nil && !errors.Is(err, release.ErrReleaseConflict) {
			return fmt.Errorf("purge release %s/%s: %w", namespace, name, err)
		}
		return err
	}

	// Soft tombstone: clear the owned set (everything was pruned) and mark
	// uninstalled, retaining the record for history/reinstall (Decision D4).
	// Only if no cast landed meanwhile: its resources were not pruned, and
	// clearing Owns would orphan them.
	err = c.releases.UpdateFunc(ctx, namespace, name, func(cur *types.Release) error {
		if cur.Operation != op {
			return fmt.Errorf("%w: %s/%s was taken over during uninstall", release.ErrReleaseConflict, namespace, name)
		}
		cur.Owns = nil
		cur.Status = types.ReleaseStatusUninstalled
		return nil
	})
	if errors.Is(err, repos.ErrNotFound) {
		return fmt.Errorf("%w: %s/%s was deleted during uninstall", release.ErrReleaseConflict, namespace, name)
	}
	return err
}

// keepForUninstall returns the volumes of rel that uninstalling it leaves. With
// opts.KeepVolumes it marks them all first, or returns ErrVolumesNotKept. Without,
// it returns ErrVolumesNeeded if a service that stays needs one.
func (c *Controller) keepForUninstall(ctx context.Context, rel *types.Release, opts UninstallOptions) ([]*types.Volume, error) {
	vols, going, err := c.volumesOf(ctx, rel)
	if !opts.KeepVolumes {
		if err != nil {
			c.log.Warn("Cannot tell which volumes of the release are kept on purpose", log.Str("release", rel.Name), log.Err(err))
		} else if err := c.refuseIfNeeded(ctx, rel, vols); err != nil {
			return nil, err
		}
		return slices.DeleteFunc(vols, func(v *types.Volume) bool { return v.Kept == nil }), nil
	}
	if err == nil {
		// Uninstall has admitted only the services that rel owns.
		prunes := make([]release.PlannedChange, len(going))
		for i, ref := range going {
			prunes[i] = release.PlannedChange{Ref: ref, Action: release.ActionPrune}
		}
		if err := c.admission.AdmitReleaseChanges(ctx, prunes); err != nil {
			return nil, err
		}
		vols, err = c.keep(ctx, vols, false)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", types.ErrVolumesNotKept, err)
	}
	if rel.Status != types.ReleaseStatusUninstalled || opts.Purge {
		return vols, nil
	}
	found := "nothing of it is"
	if len(vols) > 0 {
		names := make([]string, len(vols))
		for i, v := range vols {
			names[i] = v.String()
		}
		found = "these volumes are, or were kept before: " + strings.Join(names, ", ")
	}
	return nil, fmt.Errorf("%w: release %s/%s is deleted already, so --keep-volumes can only keep what is still being deleted, and %s. "+
		"'rune volume list -A' shows which volumes are left", types.ErrVolumesNotKept, rel.Namespace, rel.Name, found)
}

// reverseDependencyOrder returns the owned refs ordered for deletion: the
// reverse of the apply rank (services before configmaps/secrets before
// volumes), matching the reconcile prune ordering.
func reverseDependencyOrder(refs []types.OwnerRef) []types.OwnerRef {
	out := make([]types.OwnerRef, len(refs))
	copy(out, refs)
	rank := func(rt types.ResourceType) int {
		switch rt {
		case types.ResourceTypeService:
			return 0
		case types.ResourceTypeSecret:
			return 1
		case types.ResourceTypeConfigmap:
			return 2
		case types.ResourceTypeVolume:
			return 3
		default:
			return 4
		}
	}
	// Stable insertion sort keeps it dependency-free and deterministic.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && rank(out[j].ResourceType) < rank(out[j-1].ResourceType); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

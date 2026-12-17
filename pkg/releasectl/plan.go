package releasectl

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// UninstallOptions tune an uninstall (Decision D4).
type UninstallOptions struct {
	// KeepVolumes leaves all volumes, whatever their reclaim policy: those the
	// release owns, and those its services made from a claimTemplate.
	KeepVolumes bool
	// OnKept, if set, is called at the end if volumes were to be kept.
	OnKept func(KeptVolumes)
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
	if err := c.admission.AdmitReleaseReads(ctx, plan.Changes); err != nil {
		return nil, err
	}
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
func (c *Controller) Uninstall(ctx context.Context, namespace, name string, opts UninstallOptions) error {
	hold, unlock, err := c.locks.acquire(namespace, name, opUninstall, c.castTimeout+c.castGrace)
	if err != nil {
		return err
	}
	defer unlock()
	ctx, cancel := context.WithDeadline(ctx, hold.Started.Add(c.castTimeout))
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
	keepVolumes := opts.KeepVolumes || rel.KeepVolumes // every cast starts a new record
	prunes := make([]release.PlannedChange, 0, len(order))
	for _, ref := range order {
		if keepVolumes && ref.ResourceType == types.ResourceTypeVolume {
			continue
		}
		prunes = append(prunes, release.PlannedChange{Ref: ref, Action: release.ActionPrune})
	}
	if err := c.admission.AdmitReleaseChanges(ctx, prunes); err != nil {
		return err
	}

	atRisk := rel.VolumesAtRisk
	if keepVolumes && !rel.KeepVolumes {
		if atRisk, err = c.pastKeeping(ctx, order); err != nil {
			return err
		}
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
		// A release that is gone already was deleted without keeping them, and
		// stays that way.
		if cur.Status != types.ReleaseStatusUninstalled {
			cur.KeepVolumes = keepVolumes
		}
		cur.VolumesAtRisk = atRisk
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
	a := &applier{c: c, op: op, keepVolumes: keepVolumes, keptBefore: rel.KeepVolumes, volumesAtRisk: atRisk, stamp: types.OwnedBy{Release: name, Namespace: namespace, Revision: rel.Revision}}
	for _, ref := range order {
		if keepVolumes && ref.ResourceType == types.ResourceTypeVolume {
			c.log.Info("keeping volume on uninstall", log.Str("volume", ref.Key()))
			continue
		}
		known := len(a.volumesAtRisk)
		err := a.Prune(ctx, ref)
		if len(a.volumesAtRisk) > known {
			err = errors.Join(err, c.storeVolumesAtRisk(ctx, namespace, name, op, a.volumesAtRisk))
		}
		if err != nil {
			// Leave the release in uninstalling so the operator can retry; surface
			// the first failure.
			return fmt.Errorf("prune %s during uninstall: %w", ref.Key(), err)
		}
	}
	if keepVolumes && opts.OnKept != nil {
		kept := c.keptVolumes(ctx, order, a.volumesAtRisk)
		kept.TooLate = rel.Status == types.ReleaseStatusUninstalled && !rel.KeepVolumes
		opts.OnKept(kept)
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

// KeptVolumes is what became of the volumes of an uninstall that keeps them.
type KeptVolumes struct {
	// Volumes are those that are certain to stay.
	Volumes []*types.Volume
	// AtRisk are services that were gone or being deleted before. Their volumes
	// may be gone, or about to go, and so aren't in Volumes.
	AtRisk []types.OwnerRef
	// Missing are volumes of the release that no longer exist.
	Missing []types.OwnerRef
	// TooLate is set if the release was deleted before, and not by an uninstall
	// that is known to have kept them.
	TooLate bool
	// Unknown are namespaces whose volumes could not be listed.
	Unknown []string
}

// pastKeeping returns the services in refs whose volumes may already be gone.
func (c *Controller) pastKeeping(ctx context.Context, refs []types.OwnerRef) ([]types.OwnerRef, error) {
	var out []types.OwnerRef
	for _, ref := range refs {
		if ref.ResourceType != types.ResourceTypeService {
			continue
		}
		svc, err := c.orch.GetService(ctx, ref.Namespace, ref.Name)
		if err != nil && !isAbsent(err) {
			return nil, fmt.Errorf("look up %s: %w", ref.Key(), err)
		}
		if err != nil || types.VolumesPastKeeping(svc) {
			out = append(out, ref)
		}
	}
	return out, nil
}

// storeVolumesAtRisk records atRisk on the release, for a retry of uninstall op.
func (c *Controller) storeVolumesAtRisk(ctx context.Context, namespace, name, op string, atRisk []types.OwnerRef) error {
	err := c.releases.UpdateFunc(ctx, namespace, name, func(cur *types.Release) error {
		if cur.Operation != op {
			return fmt.Errorf("%w: %s/%s was taken over during uninstall", release.ErrReleaseConflict, namespace, name)
		}
		cur.VolumesAtRisk = atRisk
		return nil
	})
	if err != nil {
		return fmt.Errorf("record that the volumes of %s may be gone: %w", atRisk[len(atRisk)-1].Key(), err)
	}
	return nil
}

// keptVolumes finds the volumes that are in refs, or that a service in refs
// made from a claimTemplate.
func (c *Controller) keptVolumes(ctx context.Context, refs, atRisk []types.OwnerRef) KeptVolumes {
	named, makers, namespaces := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, ref := range refs {
		switch ref.ResourceType {
		case types.ResourceTypeVolume:
			named[ref.Namespace+"/"+ref.Name] = true
		case types.ResourceTypeService:
			makers[ref.Namespace+"/"+ref.Name] = !slices.Contains(atRisk, ref)
		default:
			continue
		}
		namespaces[ref.Namespace] = true
	}
	out := KeptVolumes{AtRisk: atRisk}
	for _, ns := range slices.Sorted(maps.Keys(namespaces)) {
		vols, err := c.volumes.List(ctx, ns)
		if err != nil {
			c.log.Warn("Could not list the volumes that were kept", log.Str("namespace", ns), log.Err(err))
			out.Unknown = append(out.Unknown, ns)
			continue
		}
		found := map[string]bool{}
		for _, v := range vols {
			found[v.Name] = true
			if named[v.Namespace+"/"+v.Name] || makers[v.OwnerService] {
				out.Volumes = append(out.Volumes, v)
			}
		}
		for _, ref := range refs {
			if ref.ResourceType == types.ResourceTypeVolume && ref.Namespace == ns && !found[ref.Name] {
				out.Missing = append(out.Missing, ref)
			}
		}
	}
	return out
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

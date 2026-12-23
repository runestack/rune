package releasectl

import (
	"context"
	"errors"
	"fmt"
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
	// KeepVolumes keeps the volumes the release owns. Uninstall refuses if its
	// services made others that would be destroyed.
	KeepVolumes bool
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
	// Show in the dry run that a secret deletion would be refused while the key
	// is unusable, so the operator sees it before running the cast for real.
	blocked, err := c.secretPrunesBlocked(ctx, plan)
	if err != nil {
		return nil, err
	}
	if len(blocked) > 0 {
		note := fmt.Sprintf("would be refused: the secret master key is unusable (%s); the cast won't delete this until the key is restored", c.secrets.KeyBlockedReason())
		blockedSet := make(map[string]bool, len(blocked))
		for _, k := range blocked {
			blockedSet[k] = true
		}
		for i := range plan.Changes {
			if plan.Changes[i].Action == release.ActionPrune && blockedSet[plan.Changes[i].Ref.Key()] {
				plan.Changes[i].Notes = append(plan.Changes[i].Notes, note)
			}
		}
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
//
// TODO: honor reclaim policy and opts.KeepVolumes in the prune path
// (currently the applier's volume Prune deletes the record; retain → release
// is a deeper change tracked alongside the DeletionOperation reclaim work).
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
	// Refuse before touching anything if this would delete secrets while the
	// master key is unusable. Deletes don't consult the gate, so without this an
	// uninstall with a missing key would delete the services and then stop at the
	// first secret (leaving the release half-gone), and with a wrong key it would
	// delete secrets the correct key could still have opened. A release with no
	// secrets, or a usable key (even with one record it can't read), is unaffected.
	if err := c.refuseSecretPruneWhileKeyBlocked(ctx, prunes, namespace, name); err != nil {
		return err
	}
	if opts.KeepVolumes {
		if err := c.checkVolumesKept(ctx, rel, opts.Purge); err != nil {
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
	a := &applier{c: c, op: op, stamp: types.OwnedBy{Release: name, Namespace: namespace, Revision: rel.Revision}}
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

// refuseSecretPruneWhileKeyBlocked refuses, before anything is pruned, an
// uninstall that would delete a secret this release still owns while the master
// key is unusable. It checks what is actually in the store, not just the refs in
// Owns: a secret the operator already deleted by name (the way out the message
// gives), or one an earlier interrupted uninstall already removed, is gone, so
// GetOwner reports it absent and it no longer blocks the repeat. A secret now
// owned by another release — matched on name and namespace, so a same-named
// release in another namespace never counts — is skipped too. Returns nil when
// the key is usable or nothing it would prune is a live secret of this release.
func (c *Controller) refuseSecretPruneWhileKeyBlocked(ctx context.Context, prunes []release.PlannedChange, releaseNamespace, releaseName string) error {
	reason := c.secrets.KeyBlockedReason()
	if reason == "" {
		return nil
	}
	var blocked []string
	for _, p := range prunes {
		if p.Action != release.ActionPrune || p.Ref.ResourceType != types.ResourceTypeSecret {
			continue
		}
		owner, found, err := c.secrets.GetOwner(ctx, p.Ref.Namespace, p.Ref.Name)
		if err != nil {
			return fmt.Errorf("check secret %s before uninstall: %w", p.Ref.Key(), err)
		}
		if !found || !owner.IsRelease(releaseName, releaseNamespace) {
			continue
		}
		blocked = append(blocked, p.Ref.Key())
	}
	if len(blocked) > 0 {
		return fmt.Errorf("refusing to uninstall: it would delete secret(s) %s while the secret master key is unusable (%s); restore the key, or delete those secrets by name first, then repeat this command", strings.Join(blocked, ", "), reason)
	}
	return nil
}

// secretPrunesBlocked returns the live, this-release-owned secrets a plan would
// delete while the master key is unusable, by ref key, or nil when the key is
// usable or nothing qualifies. Cast and dry-run share it: a cast or rollback
// that drops a secret would, with a wrong key, delete one the right key could
// still open, and with a missing key leave the release changed but the secret
// stranded. So the cast refuses up front and the dry run shows it.
func (c *Controller) secretPrunesBlocked(ctx context.Context, plan *release.Plan) ([]string, error) {
	if c.secrets.KeyBlockedReason() == "" {
		return nil, nil
	}
	var blocked []string
	for _, ch := range plan.Changes {
		if ch.Action != release.ActionPrune || ch.Ref.ResourceType != types.ResourceTypeSecret {
			continue
		}
		owner, found, err := c.secrets.GetOwner(ctx, ch.Ref.Namespace, ch.Ref.Name)
		if err != nil {
			return nil, fmt.Errorf("check secret %s: %w", ch.Ref.Key(), err)
		}
		if !found || !owner.IsRelease(plan.Release, plan.Namespace) {
			continue
		}
		blocked = append(blocked, ch.Ref.Key())
	}
	return blocked, nil
}

// checkVolumesKept refuses if uninstalling rel can't keep all its volumes.
func (c *Controller) checkVolumesKept(ctx context.Context, rel *types.Release, purge bool) error {
	var all []*types.Volume
	seen := map[string]bool{}
	for _, ref := range rel.Owns {
		if ref.ResourceType != types.ResourceTypeService || seen[ref.Namespace] {
			continue
		}
		seen[ref.Namespace] = true
		vols, err := c.volumes.List(ctx, ref.Namespace)
		if err != nil {
			return fmt.Errorf("this command deleted nothing: list the volumes in %s: %w", ref.Namespace, err)
		}
		all = append(all, vols...)
	}
	return types.CheckVolumesKept(rel, purge, all)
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

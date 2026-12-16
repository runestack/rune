package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// SetPreserveLocalVolumes tells the controller that the server keeps a
// deleted local volume's data whatever its reclaim policy
// (storage.preserveOnDelete).
func (c *Controller) SetPreserveLocalVolumes(preserve bool) { c.preserveLocal = preserve }

// dataLoss says why the service at ref cannot be brought back with its data
// once its teardown has started on its volumes, or "" if it can. Volumes are
// created again under the same name, and the drivers then find storage that
// was kept, unless the new volume is to be filled from a snapshot.
func (c *Controller) dataLoss(ctx context.Context, ref types.OwnerRef) (string, error) {
	svc, err := c.orch.GetService(ctx, ref.Namespace, ref.Name)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", ref.Key(), err)
	}
	// Without a claimTemplate, a teardown deletes no volumes.
	if !svc.HasClaimTemplateVolume() {
		return "", nil
	}
	fromSnapshot := slices.ContainsFunc(svc.Volumes, func(m types.VolumeMount) bool {
		return m.ClaimTemplate != nil && m.ClaimTemplate.Parameters[types.RestoreFromSnapshotParam] != ""
	})
	vols, err := c.volumes.List(ctx, ref.Namespace)
	if err != nil {
		return "", fmt.Errorf("list the volumes of %s: %w", ref.Key(), err)
	}
	owner := ref.Namespace + "/" + ref.Name
	for _, v := range vols {
		if v.OwnerService != owner || v.Handle == "" {
			continue // not its volume, or one that never held data
		}
		class, err := c.classes.Get(ctx, v.StorageClassName)
		if err != nil {
			class = &types.StorageClass{} // deleted since; judge by the volume alone
		}
		if v.ReclaimPolicy == types.ReclaimPolicyDelete && (!c.preserveLocal || class.Driver != "local") {
			return "deleting it deletes its volumes' data (reclaimPolicy: delete)", nil
		}
		if fromSnapshot || class.Parameters[types.RestoreFromSnapshotParam] != "" {
			return "its volumes' storage is kept, but creating them again, which casting it would also do, " +
				"fills them from their snapshot and not with the newer data", nil
		}
	}
	return "", nil
}

// errNotRestored reports a pruned service that a rollback leaves deleted.
func errNotRestored(ref types.OwnerRef, why string) error {
	return fmt.Errorf("%s was pruned and stays deleted: %s", ref.Key(), why)
}

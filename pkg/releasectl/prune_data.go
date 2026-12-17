package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	vols, err := c.volumes.List(ctx, ref.Namespace)
	if err != nil {
		return "", fmt.Errorf("list the volumes of %s: %w", ref.Key(), err)
	}
	var deleted, refilled []string
	owner := ref.Namespace + "/" + ref.Name
	for _, v := range vols {
		if !v.MadeBy(owner) || v.Kept != nil || v.Handle == "" {
			continue // it doesn't go with the service, or never held data
		}
		class, err := c.classes.Get(ctx, v.StorageClassName)
		if err != nil {
			class = &types.StorageClass{} // deleted since; judge by the volume alone
		}
		switch {
		case v.ReclaimPolicy == types.ReclaimPolicyDelete && (!c.preserveLocal || class.Driver != "local"):
			deleted = append(deleted, v.Name)
		case filledFromSnapshot(svc, v, class):
			refilled = append(refilled, v.Name)
		}
	}
	slices.Sort(deleted)
	slices.Sort(refilled)
	// The snapshot goes first: casting the service again, which the other
	// reason suggests, would overwrite what those volumes still hold.
	var why []string
	if len(refilled) > 0 {
		why = append(why, fmt.Sprintf("the data of %s is kept, but creating the service again fills it from a snapshot, over newer data. "+
			"Before you cast it again, remove %s from its volume or storage class, or save the data",
			strings.Join(refilled, ", "), types.RestoreFromSnapshotParam))
	}
	if len(deleted) > 0 {
		s := fmt.Sprintf("the data of %s is deleted with it (reclaimPolicy: delete)", strings.Join(deleted, ", "))
		if len(refilled) == 0 {
			s += ". Cast it again to start with empty volumes. To keep the data of a snapshot, first run " +
				"`rune snapshot restore <snapshot> -n " + ref.Namespace + " --as <volume> --storage-class <its class>` for each volume"
		}
		why = append(why, s)
	}
	return strings.Join(why, "; also, "), nil
}

// filledFromSnapshot reports whether v, created again from svc, starts from a
// snapshot. The template counts, not v itself: it may have changed since.
func filledFromSnapshot(svc *types.Service, v *types.Volume, class *types.StorageClass) bool {
	if class.Parameters[types.RestoreFromSnapshotParam] != "" {
		return true
	}
	return slices.ContainsFunc(svc.Volumes, func(m types.VolumeMount) bool {
		return m.ClaimTemplate != nil && m.ClaimTemplate.Parameters[types.RestoreFromSnapshotParam] != "" &&
			strings.HasPrefix(v.Name, m.Name+"-"+svc.Name+"-")
	})
}

// errNotRestored reports a pruned service that a rollback leaves deleted.
func errNotRestored(ref types.OwnerRef, why string) error {
	return fmt.Errorf("%s was pruned and stays deleted: %s", ref.Key(), why)
}

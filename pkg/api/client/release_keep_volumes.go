package client

import (
	"fmt"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
)

// checkVolumesKept refuses to keep volumes on a server that would destroy some.
// marks says if the server keeps all, and marks them as that.
func (c *ReleaseClient) checkVolumesKept(namespace, name string, purge bool) (marks bool, err error) {
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.GetRelease(ctx, &generated.GetReleaseRequest{Name: name, Namespace: namespace})
	if err != nil {
		return false, fmt.Errorf("%w: %w", types.ErrVolumesNotKept, convertGRPCError("look up the release", err))
	}
	if resp.GetCanKeepVolumes() {
		return true, nil
	}
	rel, err := protoToRelease(resp.GetRelease())
	if err != nil {
		return false, fmt.Errorf("%w: read the release: %w", types.ErrVolumesNotKept, err)
	}
	var all []*types.Volume
	seen := map[string]bool{}
	for _, ref := range rel.Owns {
		if ref.ResourceType != types.ResourceTypeService || seen[ref.Namespace] {
			continue
		}
		seen[ref.Namespace] = true
		vols, err := c.volumes.ListVolumes(ctx, &generated.ListVolumesRequest{Namespace: ref.Namespace})
		if err != nil {
			return false, fmt.Errorf("%w: %w", types.ErrVolumesNotKept, convertGRPCError("list the volumes", err))
		}
		for _, v := range vols.GetVolumes() {
			all = append(all, &types.Volume{Namespace: v.GetNamespace(), Name: v.GetName(), OwnerService: v.GetOwnerService(), ReclaimPolicy: types.ReclaimPolicy(v.GetReclaimPolicy())})
		}
	}
	return false, volumesKept(rel, purge, all)
}

// volumesKept returns ErrVolumesNotKept if such a server can't keep all volumes
// when it uninstalls rel: vols has some that rel's services made from a
// claimTemplate, and whose data goes with the service, or rel is deleted already.
// Purging a deleted release only removes its record, so that is fine.
func volumesKept(rel *types.Release, purge bool, vols []*types.Volume) error {
	if rel.Status == types.ReleaseStatusUninstalled && !purge {
		return fmt.Errorf("%w: release %s/%s is deleted already, so --keep-volumes can't keep anything any more. "+
			"'rune volume list -A' shows which volumes are left", types.ErrVolumesNotKept, rel.Namespace, rel.Name)
	}
	services := map[string]bool{}
	for _, ref := range rel.Owns {
		if ref.ResourceType == types.ResourceTypeService {
			services[ref.Namespace+"/"+ref.Name] = true
		}
	}
	var lost []string
	for _, v := range vols {
		if services[v.OwnerService] && v.ReclaimPolicy == types.ReclaimPolicyDelete {
			lost = append(lost, fmt.Sprintf("\n  rune volume detach %s -n %s", v.Name, v.Namespace))
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return fmt.Errorf("%w: this server is too old to keep volumes that services made from a claimTemplate with reclaimPolicy: delete. "+
		"If one of these services is being deleted already, its volumes may still go. "+
		"To keep them, scale their services to 0, wait until the instances are gone, run the commands below, and try again.%s",
		types.ErrVolumesNotKept, strings.Join(lost, ""))
}

func protoToKeptVolumes(kept []*generated.KeptVolume) []*types.Volume {
	var out []*types.Volume
	for _, k := range kept {
		since, _ := time.Parse(time.RFC3339, k.GetSince())
		out = append(out, &types.Volume{Namespace: k.GetNamespace(), Name: k.GetName(), Size: k.GetSize(), Kept: &types.VolumeKept{Since: since}})
	}
	return out
}

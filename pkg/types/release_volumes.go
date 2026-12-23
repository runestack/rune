package types

import (
	"errors"
	"fmt"
	"strings"
)

// ErrVolumesNotKept refuses an uninstall that was asked to keep the volumes, but
// can't, or can't tell.
var ErrVolumesNotKept = errors.New("this command deleted nothing")

// CheckVolumesKept returns ErrVolumesNotKept if an uninstall of rel can't keep
// all volumes: vols has some that its services made from a claimTemplate, and
// whose data goes with the service, or rel is deleted already. Purging a deleted
// release only removes its record, so that is fine.
func CheckVolumesKept(rel *Release, purge bool, vols []*Volume) error {
	if rel.Status == ReleaseStatusUninstalled && !purge {
		return fmt.Errorf("%w: release %s/%s is deleted already, so --keep-volumes can't keep anything any more. "+
			"'rune volume list -A' shows which volumes are left", ErrVolumesNotKept, rel.Namespace, rel.Name)
	}
	services := map[string]bool{}
	for _, ref := range rel.Owns {
		if ref.ResourceType == ResourceTypeService {
			services[ref.Namespace+"/"+ref.Name] = true
		}
	}
	var lost []string
	for _, v := range vols {
		if services[v.OwnerService] && v.ReclaimPolicy == ReclaimPolicyDelete {
			lost = append(lost, fmt.Sprintf("\n  rune volume detach %s -n %s", v.Name, v.Namespace))
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return fmt.Errorf("%w: --keep-volumes can't keep volumes that services made from a claimTemplate with reclaimPolicy: delete. "+
		"If one of these services is being deleted already, its volumes may still go. "+
		"To keep them, scale their services to 0, wait until the instances are gone, run the commands below, and try again.%s",
		ErrVolumesNotKept, strings.Join(lost, ""))
}

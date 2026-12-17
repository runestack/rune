package types

import (
	"errors"
	"fmt"
	"strings"
)

// ErrVolumesNotKept refuses an uninstall that was asked to keep the volumes, but
// would destroy some.
var ErrVolumesNotKept = errors.New("this command deleted nothing")

// CheckVolumesKept returns ErrVolumesNotKept, naming them, if vols has volumes
// that owned services made from a claimTemplate, and whose data goes when the
// service is deleted.
func CheckVolumesKept(owned []OwnerRef, vols []*Volume) error {
	services := map[string]bool{}
	for _, ref := range owned {
		if ref.ResourceType == ResourceTypeService {
			services[ref.Namespace+"/"+ref.Name] = true
		}
	}
	var lost []string
	for _, v := range vols {
		if services[v.OwnerService] && v.ReclaimPolicy == ReclaimPolicyDelete {
			lost = append(lost, v.Namespace+"/"+v.Name)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return fmt.Errorf("%w: --keep-volumes can't keep volumes that services made from a claimTemplate with reclaimPolicy: delete. "+
		"These would lose their data: %s. To keep them, scale their services to 0, wait until the instances are gone, run 'rune volume detach' on each of these volumes, and try again. "+
		"If one of these services is being deleted already, its volumes may still go",
		ErrVolumesNotKept, strings.Join(lost, ", "))
}

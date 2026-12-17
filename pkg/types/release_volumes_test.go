package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckVolumesKept(t *testing.T) {
	rel := &Release{Namespace: "default", Name: "app", Owns: []OwnerRef{{ResourceType: ResourceTypeService, Namespace: "default", Name: "db"}, {ResourceType: ResourceTypeVolume, Namespace: "default", Name: "web"}}}
	vol := func(name, owner string, policy ReclaimPolicy) *Volume {
		return &Volume{Namespace: "default", Name: name, OwnerService: owner, ReclaimPolicy: policy}
	}
	fine := []*Volume{vol("a", "default/db", ReclaimPolicyRetain), vol("b", "default/db", ""), vol("c", "default/web", ReclaimPolicyDelete),
		vol("d", "other/db", ReclaimPolicyDelete), vol("e", "", ReclaimPolicyDelete)}
	require.NoError(t, CheckVolumesKept(rel, false, fine))
	err := CheckVolumesKept(rel, false, append(fine, vol("data-db-0", "default/db", ReclaimPolicyDelete), vol("data-db-1", "default/db", ReclaimPolicyDelete)))
	require.ErrorIs(t, err, ErrVolumesNotKept)
	require.ErrorContains(t, err, "\n  rune volume detach data-db-0 -n default\n  rune volume detach data-db-1 -n default")

	deleted := &Release{Namespace: "default", Name: "app", Status: ReleaseStatusUninstalled}
	err = CheckVolumesKept(deleted, false, nil)
	require.ErrorIs(t, err, ErrVolumesNotKept)
	require.ErrorContains(t, err, "release default/app is deleted already")
	require.NoError(t, CheckVolumesKept(deleted, true, nil), "purging removes only the record")
}

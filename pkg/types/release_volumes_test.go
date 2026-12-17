package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckVolumesKept(t *testing.T) {
	owned := []OwnerRef{{ResourceType: ResourceTypeService, Namespace: "default", Name: "db"}, {ResourceType: ResourceTypeVolume, Namespace: "default", Name: "web"}}
	vol := func(name, owner string, policy ReclaimPolicy) *Volume {
		return &Volume{Namespace: "default", Name: name, OwnerService: owner, ReclaimPolicy: policy}
	}
	fine := []*Volume{vol("a", "default/db", ReclaimPolicyRetain), vol("b", "default/db", ""), vol("c", "default/web", ReclaimPolicyDelete),
		vol("d", "other/db", ReclaimPolicyDelete), vol("e", "", ReclaimPolicyDelete)}
	require.NoError(t, CheckVolumesKept(owned, fine))
	err := CheckVolumesKept(owned, append(fine, vol("data-db-0", "default/db", ReclaimPolicyDelete), vol("data-db-1", "default/db", ReclaimPolicyDelete)))
	require.ErrorIs(t, err, ErrVolumesNotKept)
	require.ErrorContains(t, err, "would lose their data: default/data-db-0, default/data-db-1. ")
}

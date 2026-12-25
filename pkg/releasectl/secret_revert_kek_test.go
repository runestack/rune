package releasectl

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// When the pre-cast secret couldn't be read (written under a different master
// key), only its metadata was captured. A revert must not restore that over the
// cast's value — doing so would re-encrypt empty data and silently wipe the
// secret. Instead it leaves the cast's value in place and reports the secret by
// name, as a delete-policy volume does.
func TestRevert_UnreadablePreImage_LeavesCastValueAndNamesSecret(t *testing.T) {
	ctx := context.Background()
	c, _ := newConflictController(t)
	ref := types.OwnerRef{ResourceType: types.ResourceTypeSecret, Namespace: "default", Name: "cfg"}

	// The cast already wrote a fresh, readable value, owned by this release.
	require.NoError(t, c.secrets.Create(ctx, &types.Secret{
		Name: "cfg", Namespace: "default", Data: map[string]string{"new": "2"}, OwnedBy: &appStamp,
	}))

	// The captured pre-image is metadata-only: the pre-cast record couldn't be
	// decrypted, so no data was recovered.
	a := &applier{c: c, stamp: appStamp, pre: map[string]preImage{
		ref.Key(): {Existed: true, Secret: &types.Secret{
			Name: "cfg", Namespace: "default", Unreadable: true, OwnedBy: &appStamp,
		}},
	}}

	err := a.Revert(ctx, ref)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cfg")
	require.Contains(t, err.Error(), "can't be restored")

	// The cast's value survives — it was not overwritten with empty data.
	got, gerr := c.secrets.Get(ctx, "default", "cfg")
	require.NoError(t, gerr)
	require.Equal(t, "2", got.Data["new"])
}

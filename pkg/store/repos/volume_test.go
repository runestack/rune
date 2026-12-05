package repos

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A volume's ID becomes a host mount path segment, so a client-supplied
// ID must be path-safe and may not change afterwards.
func TestVolumeRepo_IDValidatedAndImmutable(t *testing.T) {
	ctx := context.Background()
	r := NewVolumeRepo(store.NewTestStore())

	for _, id := range []string{"../prod/data-api-0", "a/b", ".."} {
		err := r.Create(ctx, &types.Volume{ID: id, Name: "data", Namespace: "trial", StorageClassName: "fast"})
		assert.Error(t, err, id)
	}

	v := &types.Volume{Name: "data", Namespace: "trial", StorageClassName: "fast"}
	require.NoError(t, r.Create(ctx, v))
	id := v.ID

	upd := *v
	upd.ID = "../prod/data-api-0"
	assert.Error(t, r.Update(ctx, &upd))

	upd.ID = ""
	require.NoError(t, r.Update(ctx, &upd))
	assert.Equal(t, id, upd.ID)
}

func TestVolumeRepo_ClassFrozenOnceProvisioned(t *testing.T) {
	ctx := context.Background()
	r := NewVolumeRepo(store.NewTestStore())
	require.NoError(t, r.Create(ctx, &types.Volume{Name: "data", Namespace: "default", StorageClassName: "a"}))
	cur, err := r.Get(ctx, "default", "data")
	require.NoError(t, err)
	cur.Handle, cur.Status = "/h", types.VolumeStatusAvailable
	require.NoError(t, r.Update(ctx, cur))

	changed := *cur
	changed.StorageClassName = "b"
	assert.ErrorIs(t, r.Update(ctx, &changed), types.ErrStorageClassImmutable)
	assert.ErrorIs(t, r.UpdateIf(ctx, &changed, func(*types.Volume) error { return nil }), types.ErrStorageClassImmutable)

	omitted := *cur
	omitted.StorageClassName = ""
	omitted.Size = "2Gi"
	require.NoError(t, r.Update(ctx, &omitted), "leaving the class out is not a change")
	got, err := r.Get(ctx, "default", "data")
	require.NoError(t, err)
	assert.Equal(t, "a", got.StorageClassName)
	assert.Equal(t, "2Gi", got.Size)
}

// A volume provisioned before its class was recorded can be given the
// default class's name, which is what made it, and no other.
func TestVolumeRepo_ClasslessLegacyVolumeTakesOnlyTheDefault(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Create(ctx, types.ResourceTypeStorageClass, "", "std", &types.StorageClass{Name: "std", Default: true}))
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "old", &types.Volume{
		ID: "old", Name: "old", Namespace: "default", Handle: "/h", Status: types.VolumeStatusAvailable,
	}))
	r := NewVolumeRepo(st)
	cur, err := r.Get(ctx, "default", "old")
	require.NoError(t, err)

	other := *cur
	other.StorageClassName = "fast"
	assert.ErrorIs(t, r.Update(ctx, &other), types.ErrStorageClassImmutable)

	repaired := *cur
	repaired.StorageClassName = "std"
	require.NoError(t, r.Update(ctx, &repaired))
	got, err := r.Get(ctx, "default", "old")
	require.NoError(t, err)
	assert.Equal(t, "std", got.StorageClassName)
}

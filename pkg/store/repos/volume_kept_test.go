package repos

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestVolumeRepo_Keep(t *testing.T) {
	ctx := context.Background()
	r := NewVolumeRepo(store.NewTestStore())
	require.NoError(t, r.Create(ctx, &types.Volume{Name: "data", Namespace: "default", StorageClassName: "a", ReclaimPolicy: types.ReclaimPolicyDelete}))
	get := func() *types.Volume {
		t.Helper()
		v, err := r.Get(ctx, "default", "data")
		require.NoError(t, err)
		return v
	}

	kept, err := r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	require.NotNil(t, kept.Kept)
	first := get()
	require.Equal(t, types.ReclaimPolicyRetain, first.ReclaimPolicy)
	require.Equal(t, types.ReclaimPolicyDelete, first.Kept.ReclaimPolicy)
	again, err := r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	require.True(t, again.Kept.Since.Equal(first.Kept.Since))

	// No write to the volume ends it.
	write := *first
	write.Kept, write.ReclaimPolicy, write.Size = nil, types.ReclaimPolicyDelete, "2Gi"
	require.NoError(t, r.Update(ctx, &write))
	require.NotNil(t, get().Kept)
	write = *first
	write.Kept, write.ReclaimPolicy = nil, types.ReclaimPolicyDelete
	require.NoError(t, r.UpdateIf(ctx, &write, func(*types.Volume) error { return nil }))
	require.NotNil(t, get().Kept)
	require.Equal(t, types.ReclaimPolicyRetain, get().ReclaimPolicy)

	end := func(may func(*types.Volume) bool) *types.VolumeKept {
		t.Helper()
		ended, err := r.EndKeep(ctx, "default", "data", may)
		require.NoError(t, err)
		return ended
	}
	yes := func(*types.Volume) bool { return true }
	require.Nil(t, end(func(v *types.Volume) bool { return v.Kept == nil }))
	require.NotNil(t, get().Kept)
	require.True(t, end(yes).Since.Equal(first.Kept.Since))
	require.Nil(t, get().Kept)
	require.Equal(t, types.ReclaimPolicyDelete, get().ReclaimPolicy)
	require.Nil(t, end(func(*types.Volume) bool { t.Error("it has no mark"); return true }))
	_, err = r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	end(func(v *types.Volume) bool { v.TakeRetain(&types.VolumeClaimTemplate{}); return true })
	require.Equal(t, types.ReclaimPolicyRetain, get().ReclaimPolicy)

	// One that nobody asked for stays so until someone does, whoever declares it.
	for _, leftover := range []bool{true, true} {
		left, err := r.Keep(ctx, "default", "data", leftover)
		require.NoError(t, err)
		require.True(t, left.Kept.Leftover)
		left.OwnedBy = &types.OwnedBy{Release: "app", Namespace: "default"}
		require.NoError(t, r.UpdateIf(ctx, left, func(*types.Volume) error { return nil }))
		require.True(t, get().Kept.Leftover)
	}
	for _, leftover := range []bool{false, true} {
		kept, err = r.Keep(ctx, "default", "data", leftover)
		require.NoError(t, err)
		require.False(t, kept.Kept.Leftover)
	}

	_, err = r.Keep(ctx, "default", "none", false)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = r.EndKeep(ctx, "default", "none", yes)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestVolumeRepo_SetMaker(t *testing.T) {
	ctx := context.Background()
	r := NewVolumeRepo(store.NewTestStore())
	require.NoError(t, r.Create(ctx, &types.Volume{Name: "data-db-0", Namespace: "default", StorageClassName: "a"}))
	for _, service := range []string{"default/db", "default/other"} {
		v, err := r.SetMaker(ctx, "default", "data-db-0", service)
		require.NoError(t, err)
		require.Equal(t, "default/db", v.OwnerService, "the first one stays")
	}
}

func TestVolumeRepo_KeepNeeded(t *testing.T) {
	ctx := context.Background()
	r := NewVolumeRepo(store.NewTestStore())
	require.NoError(t, r.Create(ctx, &types.Volume{Name: "data", Namespace: "default", StorageClassName: "a"}))
	v, err := r.KeepNeeded(ctx, "default", "data")
	require.NoError(t, err)
	require.True(t, v.Kept.Leftover && v.Kept.Needed)

	v, err = r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	require.False(t, v.Kept.Leftover || v.Kept.Needed, "now someone chose it")
	v, err = r.KeepNeeded(ctx, "default", "data")
	require.NoError(t, err)
	require.False(t, v.Kept.Leftover || v.Kept.Needed, "it stays chosen")

	require.NoError(t, r.Create(ctx, &types.Volume{Name: "old", Namespace: "default", StorageClassName: "a"}))
	_, err = r.Keep(ctx, "default", "old", true)
	require.NoError(t, err)
	v, err = r.KeepNeeded(ctx, "default", "old")
	require.NoError(t, err)
	require.False(t, v.Kept.Needed, "the first reason stays")
}

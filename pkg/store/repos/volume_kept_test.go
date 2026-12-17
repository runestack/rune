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

	retain := types.ReclaimPolicyRetain
	require.NoError(t, r.EndKeep(ctx, "default", "data", nil))
	require.Nil(t, get().Kept)
	require.Equal(t, types.ReclaimPolicyDelete, get().ReclaimPolicy)
	require.NoError(t, r.EndKeep(ctx, "default", "data", &retain))
	require.Equal(t, types.ReclaimPolicyDelete, get().ReclaimPolicy, "only a kept volume takes the policy")
	_, err = r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	require.NoError(t, r.EndKeep(ctx, "default", "data", &retain))
	require.Equal(t, types.ReclaimPolicyRetain, get().ReclaimPolicy)
	_, err = r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	require.NoError(t, r.EndKeep(ctx, "default", "data", new(types.ReclaimPolicy)))
	require.Empty(t, get().ReclaimPolicy)

	// What a cast only protected for its own sake stays as it was.
	left, err := r.Keep(ctx, "default", "data", true)
	require.NoError(t, err)
	require.True(t, left.Kept.Leftover)
	again, err = r.Keep(ctx, "default", "data", true)
	require.NoError(t, err)
	require.True(t, again.Kept.Leftover)
	require.NoError(t, r.EndKeep(ctx, "default", "data", &retain))
	require.Empty(t, get().ReclaimPolicy)

	// Until someone keeps it on purpose, or a release declares it.
	_, err = r.Keep(ctx, "default", "data", true)
	require.NoError(t, err)
	again, err = r.Keep(ctx, "default", "data", false)
	require.NoError(t, err)
	require.False(t, again.Kept.Leftover)
	again, err = r.Keep(ctx, "default", "data", true)
	require.NoError(t, err)
	require.False(t, again.Kept.Leftover)
	require.NoError(t, r.EndKeep(ctx, "default", "data", nil))
	for _, owner := range []*types.OwnedBy{nil, {Release: "app", Namespace: "default"}} {
		left, err = r.Keep(ctx, "default", "data", true)
		require.NoError(t, err)
		left.OwnedBy = owner
		require.NoError(t, r.UpdateIf(ctx, left, func(*types.Volume) error { return nil }))
		require.Equal(t, owner == nil, get().Kept.Leftover)
	}
	require.NoError(t, r.EndKeep(ctx, "default", "data", nil))

	_, err = r.Keep(ctx, "default", "none", false)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.ErrorIs(t, r.EndKeep(ctx, "default", "none", nil), store.ErrNotFound)
}

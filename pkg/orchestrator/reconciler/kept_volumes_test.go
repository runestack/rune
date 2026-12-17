package reconciler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

func ownedVolume(name string) *types.Volume {
	return &types.Volume{ID: name, Name: name, Namespace: "default", Handle: "/data/" + name, Status: types.VolumeStatusBound,
		ReclaimPolicy: types.ReclaimPolicyDelete, OwnerService: "default/db", BoundNode: "node-a", BoundClaim: "default/" + name}
}

// beingDeleted stores the service db, whose teardown has reached its volumes.
func beingDeleted(t *testing.T, st store.Store) *types.Service {
	svc := &types.Service{Name: "db", Namespace: "default", Metadata: cleaningVolumes()}
	require.NoError(t, st.Create(context.Background(), types.ResourceTypeService, "default", svc.Name, svc))
	return svc
}

func TestCleanupServiceVolumesLeavesKeptOnes(t *testing.T) {
	ctx := context.Background()
	for name, keep := range map[string]bool{"kept before": false, "kept by this teardown": true} {
		t.Run(name, func(t *testing.T) {
			ts := store.NewTestStore()
			kept, other := ownedVolume("data-db-0"), ownedVolume("data-db-1")
			since := time.Now().Add(-time.Hour)
			kept.Keep(since)
			for _, v := range []*types.Volume{kept, other} {
				require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", v.Name, v))
			}
			r := &Reconciler{store: ts, logger: log.NewLogger()}
			require.NoError(t, r.cleanupServiceVolumes(ctx, beingDeleted(t, ts), keep))

			var got types.Volume
			require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", kept.Name, &got))
			assert.True(t, got.Kept.Since.Equal(since))
			assert.Equal(t, types.ReclaimPolicyDelete, got.Kept.ReclaimPolicy)
			assert.Equal(t, types.VolumeStatusAvailable, got.Status, "it can be bound again")
			assert.Empty(t, got.BoundNode+got.BoundClaim)
			assert.Equal(t, "default/db", got.OwnerService, "the next service of that name finds it")

			err := ts.Get(ctx, types.ResourceTypeVolume, "default", other.Name, &got)
			if !keep {
				require.ErrorIs(t, err, store.ErrNotFound)
				return
			}
			require.NoError(t, err)
			assert.NotNil(t, got.Kept)
			assert.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
			assert.Empty(t, got.BoundNode)
		})
	}
}

// raceOnDelete runs before ahead of the delete of a volume.
type raceOnDelete struct {
	store.Store
	before func()
}

func (s *raceOnDelete) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	s.before()
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

// Both are ways to save a volume while its service is torn down, so the delete
// itself has to look.
func TestCleanupServiceVolumesLooksAgainBeforeADelete(t *testing.T) {
	ctx := context.Background()
	for name, save := range map[string]func(*types.Volume){
		"kept":     func(v *types.Volume) { v.Keep(time.Now()) },
		"detached": func(v *types.Volume) { v.OwnerService = "" },
		"declared": func(v *types.Volume) { v.OwnedBy = &types.OwnedBy{Release: "app", Namespace: "default"} },
	} {
		t.Run(name, func(t *testing.T) {
			ts := store.NewTestStore()
			vol := ownedVolume("data-db-0")
			require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
			r := &Reconciler{logger: log.NewLogger(), store: &raceOnDelete{Store: ts, before: func() {
				var v types.Volume
				require.NoError(t, ts.UpdateFunc(ctx, types.ResourceTypeVolume, "default", vol.Name, &v, func() error { save(&v); return nil }))
			}}}
			require.NoError(t, r.cleanupServiceVolumes(ctx, beingDeleted(t, ts), false))
			require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &types.Volume{}))
		})
	}

	t.Run("deleted by someone else", func(t *testing.T) {
		ts := store.NewTestStore()
		vol := ownedVolume("data-db-0")
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
		r := &Reconciler{logger: log.NewLogger(), store: &raceOnDelete{Store: ts, before: func() {
			require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, "default", vol.Name))
		}}}
		require.NoError(t, r.cleanupServiceVolumes(ctx, beingDeleted(t, ts), false))
	})
}

type failVolumeWrites struct{ store.Store }

func (s failVolumeWrites) UpdateFunc(context.Context, types.ResourceType, string, string, interface{}, func() error, ...store.UpdateOption) error {
	return errors.New("disk error")
}

// The teardown may not go on to remove the service while a volume isn't marked.
func TestCleanupServiceVolumesRetriesAFailedMark(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := ownedVolume("data-db-0")
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	r := &Reconciler{logger: log.NewLogger(), store: failVolumeWrites{ts}}
	require.ErrorContains(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "db", Namespace: "default"}, true), "keep volume data-db-0: disk error")
}

// A kept volume isn't deleted, so another user of it doesn't hold the teardown.
func TestCleanupServiceVolumesDoesNotWaitForUsersOfAKeptOne(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := ownedVolume("data-db-0")
	vol.BoundClaim = "default/web-0"
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	web := &types.Instance{ID: "i-w", Name: "web-0", Namespace: "default", ServiceName: "web", NodeID: "node-a", Status: types.InstanceStatusRunning}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", web.ID, web))
	r := &Reconciler{logger: log.NewLogger(), store: ts}
	require.NoError(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "db", Namespace: "default"}, true))
	var got types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &got))
	assert.NotNil(t, got.Kept)
	assert.Equal(t, "default/web-0", got.BoundClaim, "its user keeps it")
}

// A volume the service only claims isn't its own, so it is unbound and no more.
func TestCleanupServiceVolumesMarksOnlyOwnedOnes(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := ownedVolume("shared")
	vol.OwnerService, vol.BoundClaim = "", "default/db-0"
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	db := &types.Instance{ID: "i", Name: "db-0", Namespace: "default", ServiceName: "db", NodeID: "node-a", Status: types.InstanceStatusStopped}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", db.ID, db))
	r := &Reconciler{logger: log.NewLogger(), store: ts}
	require.NoError(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "db", Namespace: "default"}, true))
	var got types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &got))
	assert.Nil(t, got.Kept)
	assert.Empty(t, got.BoundClaim)
}

// A release that declares the volume may still want it without the service.
func TestCleanupServiceVolumesLeavesDeclaredOnes(t *testing.T) {
	ctx := context.Background()
	for _, keep := range []bool{false, true} {
		ts := store.NewTestStore()
		vol := ownedVolume("data-db-0")
		vol.OwnedBy = &types.OwnedBy{Release: "app", Namespace: "default"}
		vol.BoundNode, vol.BoundClaim = "node-a", "default/db-0"
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
		r := &Reconciler{logger: log.NewLogger(), store: ts}
		require.NoError(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "db", Namespace: "default"}, keep))
		var got types.Volume
		require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &got))
		assert.Nil(t, got.Kept)
		assert.Empty(t, got.BoundNode+got.BoundClaim, "its instances are gone")
	}
}

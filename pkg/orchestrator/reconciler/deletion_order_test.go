package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/queue"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// onVolumeDelete calls back before a volume row is deleted.
type onVolumeDelete struct {
	store.Store
	before func()
}

func (s *onVolumeDelete) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target any, check func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.before()
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

func volumeTeardown(t *testing.T) (*store.TestStore, *Reconciler, func() *types.Service) {
	ctx := context.Background()
	st := store.NewTestStore()
	now := time.Now()
	require.NoError(t, st.CreateService(ctx, &types.Service{ID: "db", Name: "db", Namespace: "default", Metadata: &types.ServiceMetadata{
		DeletionTimestamp: &now, Finalizers: []types.FinalizerType{types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup}}}))
	for _, name := range []string{"data-db-0", "data-db-1"} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", name,
			&types.Volume{ID: name, Name: name, Namespace: "default", OwnerService: "default/db", Handle: name, BoundNode: "n1", BoundClaim: "default/db-0"}))
	}
	r := &Reconciler{logger: log.NewTestLogger(), queue: queue.New("t", queue.DefaultRateLimiter()), store: st}
	return st, r, func() *types.Service {
		var s types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "db", &s))
		return &s
	}
}

// A release rollback brings the service back with its volumes if none is
// recorded as being deleted, so that must be on the record before one is.
func TestReconcileDeletion_RecordsThatVolumesGoBeforeTheyDo(t *testing.T) {
	ctx := context.Background()
	st, r, stored := volumeTeardown(t)
	deleted := 0
	r.store = &onVolumeDelete{Store: st, before: func() {
		deleted++
		assert.True(t, stored().Metadata.DeletingVolumes)
	}}
	require.NoError(t, r.reconcileDeletion(ctx, stored()))
	assert.False(t, stored().Metadata.DeletingVolumes, "only instances are gone")
	require.NoError(t, r.reconcileDeletion(ctx, stored()))
	assert.Equal(t, 2, deleted)
}

// Nothing is destroyed while another service uses the volume.
func TestReconcileDeletion_AWaitingTeardownDeletesNoVolumes(t *testing.T) {
	ctx := context.Background()
	st, r, stored := volumeTeardown(t)
	require.NoError(t, st.Delete(ctx, types.ResourceTypeVolume, "default", "data-db-1"))
	require.NoError(t, st.CreateInstance(ctx, &types.Instance{ID: "reader-0", Name: "reader-0", Namespace: "default", ServiceName: "reader",
		Status: types.InstanceStatusRunning, Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
			{VolumeName: "data-db-0", VolumeNamespace: "default", ReadOnly: true}}}}))
	require.NoError(t, r.reconcileDeletion(ctx, stored()))
	require.ErrorContains(t, r.reconcileDeletion(ctx, stored()), "still in use")
	assert.False(t, stored().Metadata.DeletingVolumes)
}

// A rollback can lift the teardown after this pass has read the service.
func TestReconcileDeletion_ALiftedTeardownDeletesNoVolumes(t *testing.T) {
	ctx := context.Background()
	st, r, stored := volumeTeardown(t)
	require.NoError(t, r.reconcileDeletion(ctx, stored()))
	read, lifted := stored(), stored()
	require.Equal(t, []types.FinalizerType{types.FinalizerTypeVolumeCleanup}, read.Metadata.Finalizers)
	lifted.Metadata = &types.ServiceMetadata{} // the store shares the old one
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "db", lifted))
	r.store = &onVolumeDelete{Store: st, before: func() { t.Error("deleted a volume of a restored service") }}
	require.NoError(t, r.reconcileDeletion(ctx, read))
	assert.Nil(t, stored().Metadata.DeletionTimestamp)
}

// Volumes that stay are no reason to refuse a rollback.
func TestReconcileDeletion_KeptVolumesAreNotRecordedAsGoing(t *testing.T) {
	for name, change := range map[string]func(*types.Volume){
		"kept":     func(v *types.Volume) { v.Keep(time.Now()) },
		"declared": func(v *types.Volume) { v.OwnedBy = &types.OwnedBy{Release: "app", Namespace: "default"} },
	} {
		ctx := context.Background()
		st, r, stored := volumeTeardown(t)
		for _, name := range []string{"data-db-0", "data-db-1"} {
			var v types.Volume
			require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeVolume, "default", name, &v, func() error { change(&v); return nil }))
		}
		recorded := false
		r.store = &onServiceWrite{Store: st, after: func() { recorded = recorded || stored().Metadata.DeletingVolumes }}
		require.NoError(t, r.reconcileDeletion(ctx, stored()), name)
		require.NoError(t, r.reconcileDeletion(ctx, stored()), name)
		assert.False(t, recorded, name)
		var vols []types.Volume
		require.NoError(t, st.List(ctx, types.ResourceTypeVolume, "default", &vols))
		assert.Len(t, vols, 2, name)
	}
}

// onServiceWrite calls back after a service was updated.
type onServiceWrite struct {
	store.Store
	after func()
}

func (s *onServiceWrite) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target any, mutate func() error, opts ...store.UpdateOption) error {
	err := s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
	if rt == types.ResourceTypeService {
		s.after()
	}
	return err
}

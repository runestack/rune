package reconciler

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// interleavingStore runs before once, just ahead of the first volume
// update, standing in for a concurrent writer.
type interleavingStore struct {
	store.Store
	once   sync.Once
	before func()
}

func (s *interleavingStore) Update(ctx context.Context, rt types.ResourceType, ns, name string, res interface{}, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.once.Do(s.before)
	}
	return s.Store.Update(ctx, rt, ns, name, res, opts...)
}

func (s *interleavingStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.once.Do(s.before)
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// Releasing a claimed volume on service teardown must not undo a write
// that landed after the volumes were listed.
func TestCleanupServiceVolumesKeepsConcurrentOwnedBy(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := &types.Volume{ID: "v-1", Name: "shared", Namespace: "default", Handle: "/data/shared",
		Status: types.VolumeStatusBound, BoundNode: "node-a", BoundClaim: "default/api-0"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	inst := &types.Instance{ID: "i-1", Name: "api-0", Namespace: "default", ServiceName: "api", ServiceID: "svc"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", inst.Name, inst))

	stamp := func() {
		var v types.Volume
		require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
		v.OwnedBy = &types.OwnedBy{Release: "app", Revision: 1, Manager: "runeset"}
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	}
	r := &Reconciler{store: &interleavingStore{Store: ts, before: stamp}, logger: log.NewLogger()}
	require.NoError(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "api", Namespace: "default"}))

	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	assert.Empty(t, v.BoundNode, "the claim is released")
	require.NotNil(t, v.OwnedBy, "the concurrent OwnedBy stamp must survive")
}

// A volume rebound to another instance after it was listed is no longer
// this service's to release.
func TestCleanupServiceVolumesLeavesARebindAlone(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := &types.Volume{ID: "v-2", Name: "shared", Namespace: "default", Handle: "/data/shared",
		Status: types.VolumeStatusBound, BoundNode: "node-a", BoundClaim: "default/api-0"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	inst := &types.Instance{ID: "i-1", Name: "api-0", Namespace: "default", ServiceName: "api", ServiceID: "svc"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", inst.Name, inst))

	rebind := func() {
		var v types.Volume
		require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
		v.BoundClaim = "default/web-0"
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	}
	r := &Reconciler{store: &interleavingStore{Store: ts, before: rebind}, logger: log.NewLogger()}
	require.NoError(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "api", Namespace: "default"}))

	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	assert.Equal(t, "default/web-0", v.BoundClaim, "the new binding stays")
	assert.Equal(t, "node-a", v.BoundNode)
}

// Tearing a service down must not unbind a volume another service's
// instance still uses: that unmounts it under them.
func TestCleanupServiceVolumesLeavesAnotherServicesUserBound(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := &types.Volume{ID: "v-3", Name: "shared", Namespace: "default", Handle: "/data/shared",
		Status: types.VolumeStatusAvailable, BoundNode: "node-a", BoundClaim: "default/api-0"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	web := &types.Instance{ID: "i-w", Name: "web-0", Namespace: "default", ServiceName: "web", NodeID: "node-a",
		Status: types.InstanceStatusRunning, Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
			{Name: "data", VolumeName: "shared", VolumeNamespace: "default"}}}}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", web.ID, web))
	api := &types.Instance{ID: "i-a", Name: "api-0", Namespace: "default", ServiceName: "api", Status: types.InstanceStatusDeleted}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", api.ID, api))

	r := &Reconciler{store: ts, logger: log.NewLogger()}
	require.NoError(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "api", Namespace: "default"}))

	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	assert.Equal(t, "node-a", v.BoundNode)
}

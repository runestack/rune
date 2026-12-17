package reconciler

import (
	"context"
	"sync"
	"testing"
	"time"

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

// A bind that shares the volume rewrites its row without moving the
// binding, and may bring a user teardown did not see. Teardown retries
// rather than unbinding, for a volume it does not own as well.
func TestCleanupServiceVolumesRetriesAfterASharingBind(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := &types.Volume{ID: "v-4", Name: "shared", Namespace: "default", Handle: "/data/shared",
		Status: types.VolumeStatusBound, BoundNode: "node-a", BoundClaim: "default/api-0"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	inst := &types.Instance{ID: "i-1", Name: "api-0", Namespace: "default", ServiceName: "api", ServiceID: "svc"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", inst.Name, inst))

	share := func() {
		var v types.Volume
		require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
		v.UpdatedAt = v.UpdatedAt.Add(time.Second)
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	}
	r := &Reconciler{store: &interleavingStore{Store: ts, before: share}, logger: log.NewLogger()}
	assert.Error(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "api", Namespace: "default"}))

	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "shared", &v))
	assert.Equal(t, "node-a", v.BoundNode, "the binding stays until the next pass checks its users")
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

// Deleting a service must not delete a volume it owns while another
// service's instance uses it: the agent would unmount it under that instance.
func TestCleanupServiceVolumesKeepsAnOwnedVolumeInUse(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	svc := &types.Service{Name: "db", Namespace: "default", Status: types.ServiceStatusDeleted}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	vol := &types.Volume{ID: "v-4", Name: "data-db-0", Namespace: "default", Handle: "/data/db",
		Status: types.VolumeStatusAvailable, OwnerService: "default/db",
		BoundNode: "node-a", BoundClaim: "default/web-0"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	web := &types.Instance{ID: "i-w", Name: "web-0", Namespace: "default", ServiceName: "web", NodeID: "node-a",
		Status: types.InstanceStatusRunning}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", web.ID, web))

	r := &Reconciler{store: ts, logger: log.NewLogger()}
	err := r.cleanupServiceVolumes(ctx, svc)
	require.Error(t, err, "the finalizer must stay while the volume is in use")
	assert.Contains(t, err.Error(), "volume default/data-db-0 still in use by instance default/web-0 of service web")
	assert.Contains(t, err.Error(), "--abandon-finalizers")

	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &v), "row deleted under its user")
	assert.Equal(t, "node-a", v.BoundNode)
	var s types.Service
	require.NoError(t, ts.Get(ctx, types.ResourceTypeService, "default", svc.Name, &s))
	assert.Equal(t, types.ServiceReasonVolumeInUse, s.StatusReason)
	assert.Equal(t, "volume default/data-db-0 still in use by instance default/web-0 of service web. "+
		"Stop that instance, or delete with --abandon-finalizers to leave the volume behind", s.StatusMessage)

	// Once the user stops, the next pass deletes the row and clears the reason.
	web.Status = types.InstanceStatusStopped
	require.NoError(t, ts.Update(ctx, types.ResourceTypeInstance, "default", web.ID, web))
	require.NoError(t, r.cleanupServiceVolumes(ctx, svc))
	assert.Error(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &v), "owned row should be deleted")
	require.NoError(t, ts.Get(ctx, types.ResourceTypeService, "default", svc.Name, &s))
	assert.Empty(t, s.StatusReason)
	assert.Empty(t, s.StatusMessage)
}

// An owned volume bound after it was listed was bound by an instance whose
// use was never checked, so it is neither released nor deleted this pass.
func TestCleanupServiceVolumesKeepsAnOwnedVolumeBoundMidPass(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	vol := &types.Volume{ID: "v-5", Name: "data-db-0", Namespace: "default", Handle: "/data/db",
		Status: types.VolumeStatusAvailable, OwnerService: "default/db"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))

	bind := func() {
		var v types.Volume
		require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &v))
		v.BoundNode, v.BoundClaim = "node-a", "default/web-0"
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", vol.Name, &v))
	}
	r := &Reconciler{store: &interleavingStore{Store: ts, before: bind}, logger: log.NewLogger()}
	require.Error(t, r.cleanupServiceVolumes(ctx, &types.Service{Name: "db", Namespace: "default"}))

	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", vol.Name, &v), "row deleted under a new binding")
	assert.Equal(t, "default/web-0", v.BoundClaim)
}

// One owned volume in use does not hold back the others, and a reason the
// teardown did not set is left alone.
func TestCleanupServiceVolumesDeletesTheFreeOwnedVolumes(t *testing.T) {
	ctx := context.Background()
	ts := store.NewTestStore()
	svc := &types.Service{Name: "db", Namespace: "default", Status: types.ServiceStatusDeleted,
		StatusReason: types.ServiceReasonUpdateStalled, StatusMessage: "left from before the delete"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	busy := &types.Volume{ID: "v-6", Name: "data-db-0", Namespace: "default", Handle: "/data/db0",
		Status: types.VolumeStatusAvailable, OwnerService: "default/db", BoundNode: "node-a", BoundClaim: "default/web-0"}
	free := &types.Volume{ID: "v-7", Name: "data-db-1", Namespace: "default", Handle: "/data/db1",
		Status: types.VolumeStatusAvailable, OwnerService: "default/db", BoundNode: "node-a", BoundClaim: "default/db-1"}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", busy.Name, busy))
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", free.Name, free))
	web := &types.Instance{ID: "i-w", Name: "web-0", Namespace: "default", ServiceName: "web", NodeID: "node-a",
		Status: types.InstanceStatusRunning}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", web.ID, web))

	r := &Reconciler{store: ts, logger: log.NewLogger()}
	require.Error(t, r.cleanupServiceVolumes(ctx, svc))
	var v types.Volume
	assert.Error(t, ts.Get(ctx, types.ResourceTypeVolume, "default", free.Name, &v), "the free volume should be deleted")
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", busy.Name, &v))

	web.Status = types.InstanceStatusStopped
	require.NoError(t, ts.Update(ctx, types.ResourceTypeInstance, "default", web.ID, web))
	require.NoError(t, ts.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	require.NoError(t, r.cleanupServiceVolumes(ctx, svc))
	var s types.Service
	require.NoError(t, ts.Get(ctx, types.ResourceTypeService, "default", svc.Name, &s))
	assert.Equal(t, types.ServiceReasonUpdateStalled, s.StatusReason)
	assert.Equal(t, "left from before the delete", s.StatusMessage)
}

// Nothing is destroyed, so there is nothing to wait for: a volume in use, or bound
// meanwhile, stays as it is, and the teardown goes on.
func TestReleaseServiceVolumes(t *testing.T) {
	ctx := context.Background()
	svc := &types.Service{Name: "db", Namespace: "default", Status: types.ServiceStatusDeleted}
	get := func(ts *store.TestStore, name string) (v types.Volume) {
		require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", name, &v))
		return v
	}
	ts := store.NewTestStore()
	require.NoError(t, ts.Create(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for name, claim := range map[string]string{"data-db-0": "default/db-0", "data-db-1": "default/web-0"} {
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", name, &types.Volume{ID: name, Name: name, Namespace: "default", Handle: "/data",
			Status: types.VolumeStatusBound, OwnerService: "default/db", ReclaimPolicy: types.ReclaimPolicyDelete, BoundNode: "node-a", BoundClaim: claim}))
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data-other-0", &types.Volume{ID: "o", Name: "data-other-0", Namespace: "default",
		OwnerService: "default/other", BoundNode: "node-a", BoundClaim: "default/other-0"}))
	web := &types.Instance{ID: "i-w", Name: "web-0", Namespace: "default", ServiceName: "web", NodeID: "node-a", Status: types.InstanceStatusRunning}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", web.ID, web))

	require.NoError(t, (&Reconciler{store: ts, logger: log.NewLogger()}).releaseServiceVolumes(ctx, svc))
	free, used := get(ts, "data-db-0"), get(ts, "data-db-1")
	assert.Empty(t, free.BoundClaim)
	assert.Empty(t, free.BoundNode)
	assert.Equal(t, types.VolumeStatusAvailable, free.Status)
	assert.Equal(t, "default/db", free.OwnerService)
	assert.Equal(t, "default/web-0", used.BoundClaim)
	another := get(ts, "data-other-0")
	assert.Equal(t, "default/other-0", another.BoundClaim)
	var s types.Service
	require.NoError(t, ts.Get(ctx, types.ResourceTypeService, "default", svc.Name, &s))
	assert.Empty(t, s.StatusReason, "it waits for nothing")

	rebind := func() {
		v := get(ts, "data-db-0")
		v.BoundNode, v.BoundClaim = "node-a", "default/web-1"
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", v.Name, &v))
	}
	r := &Reconciler{store: &interleavingStore{Store: ts, before: rebind}, logger: log.NewLogger()}
	require.NoError(t, r.releaseServiceVolumes(ctx, svc))
	rebound := get(ts, "data-db-0")
	assert.Equal(t, "default/web-1", rebound.BoundClaim)

	touch := func() {
		v := get(ts, "data-db-0")
		v.UpdatedAt = v.UpdatedAt.Add(time.Second)
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", v.Name, &v))
	}
	r = &Reconciler{store: &interleavingStore{Store: ts, before: touch}, logger: log.NewLogger()}
	require.Error(t, r.releaseServiceVolumes(ctx, svc), "read again, as it may have a new user")
	stays := get(ts, "data-db-0")
	assert.Equal(t, "default/web-1", stays.BoundClaim)
}

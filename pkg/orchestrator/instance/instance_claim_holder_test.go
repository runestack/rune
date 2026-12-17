package instance

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// claimFixture stores volume default/data, bound as given, and the
// instances, and returns a controller on node-b.
func claimFixture(t *testing.T, mode types.AccessMode, boundNode, boundClaim string, instances ...types.Instance) (*store.TestStore, *Controller) {
	t.Helper()
	ts := store.NewTestStore()
	ctx := context.Background()
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "vol-data", Name: "data", Namespace: "default", Handle: "/vol/data",
		AccessMode: mode, Status: types.VolumeStatusBound,
		BoundNode: boundNode, BoundClaim: boundClaim, CreatedAt: time.Now().UTC(),
	}))
	for i := range instances {
		in := instances[i]
		in.Namespace = "default"
		require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", in.ID, &in))
	}
	ic := NewController(ts, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")
	return ts, ic
}

func bindData(ic *Controller, inst *types.Instance) error {
	_, err := ic.resolveVolumeMount(context.Background(), &types.Service{Name: "api", Namespace: "default"}, inst,
		types.VolumeMount{Name: "data", MountPath: "/data", Claim: &types.VolumeClaim{Name: "data"}})
	return err
}

func storedData(t *testing.T, ts store.Store) types.Volume {
	t.Helper()
	var v types.Volume
	require.NoError(t, ts.Get(context.Background(), types.ResourceTypeVolume, "default", "data", &v))
	return v
}

func TestBind_LiveHolderElsewhereIsRefused(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old",
		types.Instance{ID: "id-old", Name: "api-old", NodeID: "node-a", Status: types.InstanceStatusRunning})

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Equal(t, "volume default/data is in use by instance default/api-old (Running) on node node-a: "+
		"the volume is ReadWriteOnce. "+
		"If node node-a is lost, run `rune volume detach data -n default --force` once that node is gone, "+
		"then `rune restart` this service if its instance has stalled", err.Error())
	// As CreateInstance wraps it.
	assert.Equal(t, "VolumeClaimed", classifyCreateError(fmt.Errorf("failed to resolve secret and config mounts: %w",
		fmt.Errorf("failed to resolve volume mount %q: %w", "data", err))))

	v := storedData(t, ts)
	assert.Equal(t, "node-a", v.BoundNode)
	assert.Equal(t, "default/api-old", v.BoundClaim)
}

func TestBind_DeadOrUnknownHolderIsTakenOver(t *testing.T) {
	cases := map[string]struct {
		claim  string
		holder []types.Instance
	}{
		"failed":   {"default/api-old", []types.Instance{{ID: "id-old", Name: "api-old", Status: types.InstanceStatusFailed}}},
		"stopped":  {"default/api-old", []types.Instance{{ID: "id-old", Name: "api-old", Status: types.InstanceStatusStopped}}},
		"exited":   {"default/api-old", []types.Instance{{ID: "id-old", Name: "api-old", Status: types.InstanceStatusExited}}},
		"stalled":  {"default/api-old", []types.Instance{{ID: "id-old", Name: "api-old", Status: types.InstanceStatusStalled}}},
		"deleted":  {"default/api-old", []types.Instance{{ID: "id-old", Name: "api-old", Status: types.InstanceStatusDeleted}}},
		"missing":  {"default/api-old", nil},
		"unbound":  {"", nil},
		"template": {"api/data/0", nil}, // the string a claim-template row is created with
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", tc.claim, tc.holder...)
			require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
			v := storedData(t, ts)
			assert.Equal(t, "node-b", v.BoundNode)
			assert.Equal(t, "default/api-new", v.BoundClaim)
		})
	}
}

// An instance re-running its own create holds the claim already.
func TestBind_OwnClaimRebinds(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-0",
		types.Instance{ID: "id-0", Name: "api-0", Status: types.InstanceStatusPending})
	require.NoError(t, bindData(ic, &types.Instance{ID: "id-0", Name: "api-0"}))
	assert.Equal(t, "node-b", storedData(t, ts).BoundNode)
}

// A stateful slot's replacement has its predecessor's name. While the
// predecessor is still tearing down on node-a, the replacement on node-b
// waits; once the predecessor is gone, it binds.
func TestBind_StatefulSlotWaitsForItsPredecessor(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-0",
		types.Instance{ID: "id-old", Name: "api-0", NodeID: "node-a", Status: types.InstanceStatusTerminating})
	replacement := &types.Instance{ID: "id-new", Name: "api-0", NodeID: "node-b", Status: types.InstanceStatusPending}

	err := bindData(ic, replacement)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in use by instance default/api-0 (Terminating) on node node-a")
	assert.Equal(t, "node-a", storedData(t, ts).BoundNode)

	var old types.Instance
	require.NoError(t, ts.UpdateFunc(context.Background(), types.ResourceTypeInstance, "default", "id-old", &old, func() error {
		old.Status = types.InstanceStatusDeleted
		return nil
	}))
	require.NoError(t, bindData(ic, replacement))
	v := storedData(t, ts)
	assert.Equal(t, "node-b", v.BoundNode)
	assert.Equal(t, "default/api-0", v.BoundClaim)
}

func TestBind_SharedVolume(t *testing.T) {
	holder := types.Instance{ID: "id-old", Name: "api-old", NodeID: "node-b", Status: types.InstanceStatusRunning}

	t.Run("same node shares without taking the claim", func(t *testing.T) {
		ts, ic := claimFixture(t, types.AccessModeRWX, "node-b", "default/api-old", holder)
		require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		assert.Equal(t, "default/api-old", storedData(t, ts).BoundClaim)
	})
	t.Run("RWO on the same node is refused", func(t *testing.T) {
		_, ic := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-old", holder)
		err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
		require.Error(t, err)
		assert.Equal(t, "volume default/data is in use by instance default/api-old (Running) on node node-b: "+
			"the volume is ReadWriteOnce, so only one instance may write it", err.Error())
	})
	t.Run("another node is refused", func(t *testing.T) {
		elsewhere := holder
		elsewhere.NodeID = "node-a"
		ts, ic := claimFixture(t, types.AccessModeRWX, "node-a", "default/api-old", elsewhere)
		err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "a ReadWriteMany volume is shared only on the node it is bound to")
		assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
	})
}

// failingInstanceList fails every instance listing.
type failingInstanceList struct{ *store.TestStore }

func (s failingInstanceList) ListAll(ctx context.Context, rt types.ResourceType, out interface{}) error {
	if rt == types.ResourceTypeInstance {
		return errors.New("store unavailable")
	}
	return s.TestStore.ListAll(ctx, rt, out)
}

// Not knowing who holds the volume is not a licence to take it.
func TestBind_HolderLookupErrorRefuses(t *testing.T) {
	ts, _ := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old")
	ic := NewController(failingInstanceList{ts}, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "check which instances use it (will retry)")
	assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
}

// A claim taken by a live instance between the holder check and the write
// is checked again, not overwritten.
func TestBind_ClaimTakenDuringBindIsRechecked(t *testing.T) {
	ts, _ := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old",
		types.Instance{ID: "id-old", Name: "api-old", Status: types.InstanceStatusFailed},
		types.Instance{ID: "id-z", Name: "api-z", NodeID: "node-c", Status: types.InstanceStatusPending})
	takeOver := func() {
		var v types.Volume
		require.NoError(t, ts.UpdateFunc(context.Background(), types.ResourceTypeVolume, "default", "data", &v, func() error {
			v.BoundNode, v.BoundClaim = "node-c", "default/api-z"
			return nil
		}))
	}
	ic := NewController(&interleavingStore{Store: ts, before: takeOver}, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in use by instance default/api-z (Pending) on node node-c")
	v := storedData(t, ts)
	assert.Equal(t, "node-c", v.BoundNode)
	assert.Equal(t, "default/api-z", v.BoundClaim)
}

// mounting records that in mounts default/data.
func mounting(in types.Instance, readOnly bool) types.Instance {
	in.Metadata = &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
		{Name: "data", MountPath: "/data", VolumeName: "data", VolumeNamespace: "default", ReadOnly: readOnly},
	}}
	return in
}

func bindDataReadOnly(ic *Controller, inst *types.Instance) error {
	_, err := ic.resolveVolumeMount(context.Background(), &types.Service{Name: "api", Namespace: "default"}, inst,
		types.VolumeMount{Name: "data", MountPath: "/data", ReadOnly: true, Claim: &types.VolumeClaim{Name: "data"}})
	return err
}

// Readers and writers share a ReadWriteOnce volume on one node; only a
// second writer is refused.
func TestBind_SameNodeReadersShare(t *testing.T) {
	writer := mounting(types.Instance{ID: "id-w", Name: "api-w", NodeID: "node-b", Status: types.InstanceStatusRunning}, false)
	reader := mounting(types.Instance{ID: "id-r", Name: "api-r", NodeID: "node-b", Status: types.InstanceStatusRunning}, true)

	t.Run("reader joins a writer", func(t *testing.T) {
		ts, ic := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-w", writer)
		require.NoError(t, bindDataReadOnly(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		assert.Equal(t, "default/api-w", storedData(t, ts).BoundClaim)
	})
	t.Run("writer joins readers and takes the claim", func(t *testing.T) {
		ts, ic := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-r", reader)
		require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		v := storedData(t, ts)
		assert.Equal(t, "node-b", v.BoundNode)
		assert.Equal(t, "default/api-new", v.BoundClaim)
	})
	t.Run("ReadOnlyMany shares", func(t *testing.T) {
		ts, ic := claimFixture(t, types.AccessModeROX, "node-b", "default/api-w", writer)
		require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		assert.Equal(t, "default/api-w", storedData(t, ts).BoundClaim)
	})
}

// An instance sharing the volume is not in the claim. When the claim's
// holder dies, a bind elsewhere must still see the sharer.
func TestBind_SharerOutsideTheClaimBlocksAMove(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWX, "node-a", "default/api-old",
		types.Instance{ID: "id-old", Name: "api-old", NodeID: "node-a", Status: types.InstanceStatusFailed},
		mounting(types.Instance{ID: "id-s", Name: "api-sharer", NodeID: "node-a", Status: types.InstanceStatusRunning}, false))

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in use by instance default/api-sharer (Running) on node node-a")
	assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
}

// churningStore moves the claim to a different, dead holder before every
// volume write, so every attempt finds the claim changed.
type churningStore struct {
	*store.TestStore
	n     int
	extra func(v *types.Volume)
}

func (s *churningStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.n++
		var v types.Volume
		if err := s.TestStore.UpdateFunc(ctx, rt, ns, name, &v, func() error {
			v.BoundClaim = fmt.Sprintf("default/ghost-%d", s.n)
			if s.extra != nil {
				s.extra(&v)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

func TestBind_ClaimThatKeepsMovingGivesUp(t *testing.T) {
	ts, _ := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old")
	cs := &churningStore{TestStore: ts}
	ic := NewController(cs, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "its claim kept changing (will retry)")
	assert.Equal(t, bindAttempts, cs.n)
	assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
}

// A volume released while a bind was retrying is not bound.
func TestBind_VolumeReleasedMidBindIsNotBound(t *testing.T) {
	ts, _ := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old")
	cs := &churningStore{TestStore: ts, extra: func(v *types.Volume) { v.Status = types.VolumeStatusReleased }}
	ic := NewController(cs, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not ready (status=Released")
	assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
}

// Two writers joining readers at once: the second finds the claim taken by
// the first, who may write, and is refused.
func TestBind_ConcurrentWritersMeetInTheWrite(t *testing.T) {
	reader := mounting(types.Instance{ID: "id-r", Name: "api-r", NodeID: "node-b", Status: types.InstanceStatusRunning}, true)
	ts, _ := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-r", reader,
		types.Instance{ID: "id-w1", Name: "api-w1", NodeID: "node-b", Status: types.InstanceStatusPending})
	firstWriter := func() {
		var v types.Volume
		require.NoError(t, ts.UpdateFunc(context.Background(), types.ResourceTypeVolume, "default", "data", &v, func() error {
			v.BoundClaim = "default/api-w1"
			return nil
		}))
	}
	ic := NewController(&interleavingStore{Store: ts, before: firstWriter}, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-w2", Name: "api-w2"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in use by instance default/api-w1 (Pending) on node node-b")
	assert.Equal(t, "default/api-w1", storedData(t, ts).BoundClaim)
}

// `rune volume detach --force` clears the binding; the holder's record
// still says Running on its lost node, but an unbound volume is mounted
// nowhere, so the bind goes ahead.
func TestBind_ForceDetachFreesAVolumeHeldOnALostNode(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWO, "", "",
		mounting(types.Instance{ID: "id-old", Name: "api-old", NodeID: "node-a", Status: types.InstanceStatusRunning}, false))
	require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
	v := storedData(t, ts)
	assert.Equal(t, "node-b", v.BoundNode)
	assert.Equal(t, "default/api-new", v.BoundClaim)
}

// A claim reaches across namespaces: the user in another namespace,
// mounting the volume by its own namespace, is still seen.
func TestBind_UserInAnotherNamespace(t *testing.T) {
	ts := store.NewTestStore()
	ctx := context.Background()
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "shared", "data", &types.Volume{
		ID: "vol-data", Name: "data", Namespace: "shared", Handle: "/vol/data", AccessMode: types.AccessModeRWO,
		Status: types.VolumeStatusBound, BoundNode: "node-a", BoundClaim: "other/gone",
	}))
	user := types.Instance{ID: "id-u", Name: "worker-0", Namespace: "other", NodeID: "node-a", Status: types.InstanceStatusRunning,
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{{Name: "d", VolumeName: "data", VolumeNamespace: "shared"}}}}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "other", user.ID, &user))
	ic := NewController(ts, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	_, err := ic.resolveVolumeMount(ctx, &types.Service{Name: "api", Namespace: "default"}, &types.Instance{ID: "id-new", Name: "api-new"},
		types.VolumeMount{Name: "data", MountPath: "/data", Claim: &types.VolumeClaim{Name: "shared/data"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volume shared/data is in use by instance other/worker-0 (Running) on node node-a")
}

// A force-detach frees the volume for good, not for one attempt: the old
// user's record still says Running on its lost node, but the volume is no
// longer bound there, so a retry of the new bind passes too.
func TestBind_ForceDetachHoldsAcrossRetries(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWO, "", "",
		mounting(types.Instance{ID: "id-old", Name: "api-old", NodeID: "node-a", Status: types.InstanceStatusRunning}, false))
	next := &types.Instance{ID: "id-new", Name: "api-new"}
	require.NoError(t, bindData(ic, next))
	require.NoError(t, bindData(ic, next), "the retry")
	assert.Equal(t, "node-b", storedData(t, ts).BoundNode)
}

func TestBind_ReadOnly(t *testing.T) {
	t.Run("takes an unbound volume", func(t *testing.T) {
		ts, ic := claimFixture(t, types.AccessModeRWO, "", "")
		require.NoError(t, bindDataReadOnly(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		assert.Equal(t, "node-b", storedData(t, ts).BoundNode)
	})
	t.Run("is refused where a user elsewhere holds it", func(t *testing.T) {
		ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old",
			types.Instance{ID: "id-old", Name: "api-old", NodeID: "node-a", Status: types.InstanceStatusRunning})
		require.Error(t, bindDataReadOnly(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
	})
}

// The instance a claim names counts as a writer until its mounts are
// recorded, and stops counting once they are recorded without the volume.
func TestBind_ClaimNamedInstanceMounts(t *testing.T) {
	t.Run("unrecorded blocks a writer", func(t *testing.T) {
		_, ic := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-x",
			types.Instance{ID: "id-x", Name: "api-x", NodeID: "node-b", Status: types.InstanceStatusPending})
		require.Error(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
	})
	t.Run("recorded without the volume does not", func(t *testing.T) {
		x := types.Instance{ID: "id-x", Name: "api-x", NodeID: "node-a", Status: types.InstanceStatusRunning,
			Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{{Name: "logs", VolumeName: "logs", VolumeNamespace: "default"}}}}
		ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-x", x)
		require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
		assert.Equal(t, "default/api-new", storedData(t, ts).BoundClaim)
	})
}

// Two writers binding an unbound volume at once: the second's write finds
// the first's binding, and the first is a writer there.
func TestBind_WritersRacingForAnUnboundVolume(t *testing.T) {
	ts, _ := claimFixture(t, types.AccessModeRWO, "", "",
		types.Instance{ID: "id-w1", Name: "api-w1", NodeID: "node-b", Status: types.InstanceStatusPending})
	firstWriter := func() {
		var v types.Volume
		require.NoError(t, ts.UpdateFunc(context.Background(), types.ResourceTypeVolume, "default", "data", &v, func() error {
			v.BoundNode, v.BoundClaim = "node-b", "default/api-w1"
			return nil
		}))
	}
	ic := NewController(&interleavingStore{Store: ts, before: firstWriter}, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-w2", Name: "api-w2"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in use by instance default/api-w1 (Pending) on node node-b")
	assert.Equal(t, "default/api-w1", storedData(t, ts).BoundClaim)
}

// A user with no node recorded is assumed to be where the volume is bound.
func TestBind_UserWithNoNodeCountsWhereBound(t *testing.T) {
	ts, ic := claimFixture(t, types.AccessModeRWO, "node-a", "default/api-old",
		types.Instance{ID: "id-old", Name: "api-old", Status: types.InstanceStatusRunning})
	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "in use by instance default/api-old (Running) on node node-a")
	assert.Equal(t, "node-a", storedData(t, ts).BoundNode)
}

// fencingStore marks the volume Released, binding untouched, just before
// the binder writes: a delete that found no users and fenced it.
type fencingStore struct {
	*store.TestStore
	once sync.Once
}

func (s *fencingStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.once.Do(func() {
			var v types.Volume
			_ = s.TestStore.UpdateFunc(ctx, rt, ns, name, &v, func() error {
				v.Status = types.VolumeStatusReleased
				return nil
			})
		})
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A volume a delete has fenced is not bound, even with its binding as read.
func TestBind_VolumeFencedForDeleteIsNotBound(t *testing.T) {
	ts, _ := claimFixture(t, types.AccessModeRWO, "", "")
	fs := &fencingStore{TestStore: ts}
	ic := NewController(fs, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")

	err := bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not ready (status=Released")
	assert.Empty(t, storedData(t, ts).BoundNode)
}

// A bind that keeps the binding as it is still writes, so a delete that
// fenced the volume in the meantime refuses it: the claimant restarting on
// its own node, and a reader sharing.
func TestBind_NoChangeBindsRefuseAFencedVolume(t *testing.T) {
	t.Run("own claim", func(t *testing.T) {
		ts, _ := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-0")
		ic := NewController(&fencingStore{TestStore: ts}, manager.NewTestRunnerManager(nil), log.NewLogger())
		ic.SetEndpointPublisher(nil, "node-b")
		err := bindData(ic, &types.Instance{ID: "id-0", Name: "api-0"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not ready (status=Released")
	})
	t.Run("shared reader", func(t *testing.T) {
		holder := mounting(types.Instance{ID: "id-0", Name: "api-0", NodeID: "node-b", Status: types.InstanceStatusRunning}, false)
		ts, _ := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-0", holder)
		ic := NewController(&fencingStore{TestStore: ts}, manager.NewTestRunnerManager(nil), log.NewLogger())
		ic.SetEndpointPublisher(nil, "node-b")
		err := bindDataReadOnly(ic, &types.Instance{ID: "id-1", Name: "api-1"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is not ready (status=Released")
	})
}

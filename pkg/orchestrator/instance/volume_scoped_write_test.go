package instance

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// interleavingStore runs before once, just ahead of the first volume
// update, standing in for a concurrent writer that lands between a
// writer's read and its write.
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

// stampOwnedBy is the concurrent write: a release adopting the volume.
func stampOwnedBy(t *testing.T, ts *store.TestStore, ns, name string) func() {
	return func() {
		var v types.Volume
		require.NoError(t, ts.Get(context.Background(), types.ResourceTypeVolume, ns, name, &v))
		v.OwnedBy = &types.OwnedBy{Release: "app", Revision: 1, Manager: "runeset"}
		require.NoError(t, ts.Update(context.Background(), types.ResourceTypeVolume, ns, name, &v))
	}
}

// Binding a volume must not undo a write that landed after it was read.
func TestBindVolumeKeepsConcurrentOwnedBy(t *testing.T) {
	ts := store.NewTestStore()
	putVolume(t, ts, "default", "data", "/var/lib/rune/volumes/default/data", types.VolumeStatusAvailable)
	ic := NewController(&interleavingStore{Store: ts, before: stampOwnedBy(t, ts, "default", "data")},
		manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-a")

	_, err := ic.resolveVolumeMount(context.Background(), &types.Service{Name: "api", Namespace: "default"},
		&types.Instance{Name: "api-0"}, types.VolumeMount{Name: "data", MountPath: "/data", Claim: &types.VolumeClaim{Name: "data"}})
	require.NoError(t, err)

	var v types.Volume
	require.NoError(t, ts.Get(context.Background(), types.ResourceTypeVolume, "default", "data", &v))
	assert.Equal(t, "node-a", v.BoundNode)
	require.NotNil(t, v.OwnedBy, "the concurrent OwnedBy stamp must survive the bind")
}

// Recording an initialization must not undo a write that landed after it was read.
func TestRecordInitKeepsConcurrentOwnedBy(t *testing.T) {
	ts := store.NewTestStore()
	putVolume(t, ts, "default", "data", "/var/lib/rune/volumes/default/data", types.VolumeStatusAvailable)
	ic := NewController(&interleavingStore{Store: ts, before: stampOwnedBy(t, ts, "default", "data")},
		manager.NewTestRunnerManager(nil), log.NewLogger())
	inst := &types.Instance{Name: "api-0", Namespace: "default", Metadata: &types.InstanceMetadata{
		VolumeMounts: []types.ResolvedVolumeMount{{Name: "data", MountPath: "/data", VolumeName: "data", Source: t.TempDir()}},
	}}

	_, err := ic.beginInit(context.Background(), &types.Service{ID: "svc-1", Name: "web", Namespace: "default",
		InitSteps: []types.InitStep{{Name: "format"}}}, inst)
	require.NoError(t, err)

	var v types.Volume
	require.NoError(t, ts.Get(context.Background(), types.ResourceTypeVolume, "default", "data", &v))
	assert.Equal(t, []string{"."}, v.Initializing["default/web"].SubPaths)
	require.NotNil(t, v.OwnedBy, "the concurrent OwnedBy stamp must survive")
}

package volumes

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readFailStore fails volume reads with failure while it is set.
type readFailStore struct {
	*store.TestStore
	failure error
}

func (s *readFailStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}) error {
	if rt == types.ResourceTypeVolume && s.failure != nil {
		return s.failure
	}
	return s.TestStore.Get(ctx, rt, ns, name, target)
}

// A volume read that fails is not a volume that is gone, even worded "not
// found" as Badger words a missing value-log file. Taken as gone, the agent
// unmounts and detaches a disk a container is still using.
func TestSubsystem_ACorruptReadKeepsTheMount(t *testing.T) {
	const nodeID = "node-A"
	ctx := context.Background()
	st := &readFailStore{TestStore: store.NewTestStore()}
	drv := &fakeDriver{name: "fake"}
	sub, err := New(Config{
		Store:         st,
		NodeID:        nodeID,
		Lookup:        func(context.Context, *types.Volume) (driver.Driver, error) { return drv, nil },
		MountRoot:     t.TempDir(),
		ReleaseOnStop: true,
		Logger:        log.NewLogger(),
	})
	require.NoError(t, err)

	vol := boundVolume("v-1", "default", "data", nodeID)
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
	require.NoError(t, sub.reconcile(ctx, vol))
	_, ok := sub.MountTargetFor(vol.MountKey())
	require.True(t, ok, "mounted")

	st.failure = errors.New("file with ID: 3 not found")
	for _, typ := range []store.WatchEventType{store.WatchEventDeleted, store.WatchEventUpdated} {
		err := sub.handle(ctx, store.WatchEvent{Type: typ, ResourceType: types.ResourceTypeVolume, Namespace: vol.Namespace, Name: vol.Name})
		assert.ErrorIs(t, err, st.failure, "%s event", typ)
	}
	assert.ErrorIs(t, sub.releaseOrphans(ctx, map[string]bool{}), st.failure, "orphan sweep")
	assert.True(t, sub.stillWanted(ctx, parkedRecord{Namespace: vol.Namespace, Name: vol.Name, Handle: vol.Handle}), "parked retry")

	_, ok = sub.MountTargetFor(vol.MountKey())
	assert.True(t, ok, "still mounted")
	_, detaches, _, unmounts := drv.snapshot()
	assert.Zero(t, detaches)
	assert.Zero(t, unmounts)
}

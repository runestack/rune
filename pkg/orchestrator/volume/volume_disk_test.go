package volume

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// fillingDriver is a disk that fills up while a volume is being created.
type fillingDriver struct {
	*retryTestDriver
	free *atomic.Uint64
}

func (d fillingDriver) Provision(ctx context.Context, o driver.OpContext, r driver.ProvisionRequest) (driver.VolumeHandle, error) {
	d.free.Store(100)
	return d.retryTestDriver.Provision(ctx, o, r)
}

func (d fillingDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{AccessModes: []types.AccessMode{types.AccessModeRWO}, Snapshots: true}
}

func (d fillingDriver) Snapshot(context.Context, driver.OpContext, driver.SnapshotRequest) (driver.SnapshotHandle, error) {
	d.free.Store(100)
	time.AfterFunc(100*time.Millisecond, func() { d.free.Store(2000) })
	return "snapshot-1", nil
}

func TestSnapshotController_RecordsTheHandleOnceThereIsSpaceAgain(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	ctx := context.Background()
	name := uniqueRetryDriverName("filling")
	driver.Register(name, func(map[string]any) (driver.Driver, error) {
		return fillingDriver{&retryTestDriver{name: name}, &free}, nil
	})
	require.NoError(t, st.Create(ctx, types.ResourceTypeStorageClass, "", "sc", &types.StorageClass{ID: "sc", Name: "sc", Driver: name}))
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "data", Name: "data", Namespace: "default", StorageClassName: "sc", Size: "1Mi", Handle: "disk-1",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusAvailable,
	}))
	c, err := NewSnapshotController(SnapshotOptions{Store: st, Logger: log.NewTestLogger()})
	require.NoError(t, err)
	require.NoError(t, c.Start(ctx))
	defer func() { _ = c.Stop() }()

	require.NoError(t, st.Create(ctx, types.ResourceTypeSnapshot, "default", "snap", &types.Snapshot{
		ID: "snap", Name: "snap", Namespace: "default", SourceVolume: "data", Phase: types.SnapshotPhasePending,
	}))
	var s types.Snapshot
	require.Eventually(t, func() bool {
		require.NoError(t, st.Get(ctx, types.ResourceTypeSnapshot, "default", "snap", &s))
		return s.Phase == types.SnapshotPhaseReady
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "snapshot-1", s.Handle)
}

// A cloud disk whose handle isn't recorded is one that nobody finds again.
func TestVolumeController_RecordsTheHandleOnceThereIsSpaceAgain(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	ctx := context.Background()
	name := uniqueRetryDriverName("filling")
	d := fillingDriver{&retryTestDriver{name: name, successHandle: "disk-1"}, &free}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })
	require.NoError(t, st.Create(ctx, types.ResourceTypeStorageClass, "", "sc", &types.StorageClass{ID: "sc", Name: "sc", Driver: name}))
	c, err := NewController(Options{Store: st, Logger: log.NewTestLogger()})
	require.NoError(t, err)
	require.NoError(t, c.Start(ctx))
	defer func() { _ = c.Stop() }()

	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "data", Name: "data", Namespace: "default", StorageClassName: "sc", Size: "1Mi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending,
	}))
	require.Eventually(t, func() bool { return d.callCount() > 0 }, 5*time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	free.Store(2000)
	var v types.Volume
	require.Eventually(t, func() bool {
		require.NoError(t, st.Get(ctx, types.ResourceTypeVolume, "default", "data", &v))
		return v.Handle != ""
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, driver.VolumeHandle("disk-1"), driver.VolumeHandle(v.Handle))
	require.Equal(t, 1, d.callCount())
}

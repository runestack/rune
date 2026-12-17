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

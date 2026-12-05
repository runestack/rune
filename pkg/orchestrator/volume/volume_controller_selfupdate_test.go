package volume

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

func TestIsSelfUpdate_BySource(t *testing.T) {
	c := &volumeController{}
	assert.True(t, c.isSelfUpdate(store.WatchEvent{Type: store.WatchEventUpdated, Source: store.EventSourceVolumeController}))
	assert.False(t, c.isSelfUpdate(store.WatchEvent{Type: store.WatchEventUpdated, Source: store.EventSourceAPI}))
	assert.False(t, c.isSelfUpdate(store.WatchEvent{Type: store.WatchEventUpdated}), "an unsourced write is someone else's")
	assert.False(t, c.isSelfUpdate(store.WatchEvent{Type: store.WatchEventCreated, Source: store.EventSourceVolumeController}))
}

// A write to the volume while its Provision runs queues an event that
// still says Provisioning. It must not start a second Provision.
func TestVolumeController_WriteDuringProvisionProvisionsOnce(t *testing.T) {
	name := uniqueRetryDriverName("gated-once")
	started, release := make(chan struct{}), make(chan struct{})
	d := &gatedDriver{
		retryTestDriver: &retryTestDriver{name: name, successHandle: "/tmp/" + name},
		started:         started,
		release:         release,
	}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-once", name)
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger()})
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(ctx))
	t.Cleanup(func() { _ = ctrl.Stop() })

	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-once", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	<-started
	// A release adopts the volume while the driver is provisioning.
	adopted := loadVolume(t, ts, "default", "data")
	adopted.OwnedBy = &types.OwnedBy{Release: "app", Namespace: "default", Manager: types.ManagerRuneset}
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", adopted, store.WithSource(store.EventSourceAPI)))
	close(release)

	waitFor(t, 3*time.Second, func() error {
		if loadVolume(t, ts, "default", "data").Status != types.VolumeStatusAvailable {
			return errors.New("not yet available")
		}
		return nil
	})
	time.Sleep(300 * time.Millisecond) // let the queued event be handled
	assert.Equal(t, 1, d.callCount(), "provisioned exactly once")
}

// failingOnce fails the first volume UpdateFunc, as a store error would.
type failingOnce struct {
	store.Store
	once sync.Once
}

func (s *failingOnce) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		var fail bool
		s.once.Do(func() { fail = true })
		if fail {
			return errors.New("store unavailable")
		}
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A failed status write must leave nothing behind that swallows the next
// real update: the volume is still provisioned when someone touches it.
func TestVolumeController_FailedWriteDoesNotSwallowTheNextUpdate(t *testing.T) {
	name := uniqueRetryDriverName("after-fail")
	d := &retryTestDriver{name: name, successHandle: "/tmp/" + name}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-after", name)
	ctrl, err := NewController(Options{Store: &failingOnce{Store: ts}, Logger: log.NewLogger()})
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(ctx))
	t.Cleanup(func() { _ = ctrl.Stop() })

	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-after", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	time.Sleep(200 * time.Millisecond) // the first reconcile's write fails

	touched := loadVolume(t, ts, "default", "data")
	touched.Labels = map[string]string{"touched": "yes"}
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", touched, store.WithSource(store.EventSourceAPI)))

	waitFor(t, 3*time.Second, func() error {
		if loadVolume(t, ts, "default", "data").Status != types.VolumeStatusAvailable {
			return errors.New("the update after the failed write was swallowed")
		}
		return nil
	})
}

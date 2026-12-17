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
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Provision was never called")
	}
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

// The controller's status writes must carry its source on the event, or
// isSelfUpdate has nothing to recognise.
func TestUpdateStatus_TagsItsEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	events, err := ts.Watch(ctx, types.ResourceTypeVolume, "default")
	require.NoError(t, err)
	c := &volumeController{store: ts, logger: log.NewLogger()}
	vol := loadVolume(t, ts, "default", "data")
	require.NoError(t, c.updateStatus(ctx, vol, types.VolumeStatusProvisioning, "", ""))

	select {
	case ev := <-events:
		assert.Equal(t, store.EventSourceVolumeController, ev.Source)
		assert.True(t, c.isSelfUpdate(ev))
	case <-time.After(2 * time.Second):
		t.Fatal("no event for the status write")
	}
}

// timerRetryDriver fails its first Provision, then holds the second open
// until release, standing in for a slow cloud provision on the timer retry.
type timerRetryDriver struct {
	*retryTestDriver
	mu      sync.Mutex
	n       int
	started chan struct{}
	release chan struct{}
}

func (d *timerRetryDriver) Provision(ctx context.Context, op driver.OpContext, req driver.ProvisionRequest) (driver.VolumeHandle, error) {
	d.mu.Lock()
	d.n++
	n := d.n
	d.mu.Unlock()
	switch n {
	case 1:
		return "", errors.New("transient provider error")
	case 2:
		close(d.started)
		<-d.release
	}
	return driver.VolumeHandle("/tmp/" + d.name), nil
}

func (d *timerRetryDriver) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

// An operator's retry-provision while the timer's retry is provisioning
// must not start a second Provision: the timer has moved the row out of
// Failed, so the retry (which accepts only Failed or Stalled) is refused.
func TestVolumeController_OperatorRetryDuringTimerRetryProvisionsOnce(t *testing.T) {
	name := uniqueRetryDriverName("timer-retry")
	d := &timerRetryDriver{retryTestDriver: &retryTestDriver{name: name}, started: make(chan struct{}), release: make(chan struct{})}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-timer", name)
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger(),
		ProvisionBaseBackoff: 20 * time.Millisecond, ProvisionMaxBackoff: 20 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(ctx))
	t.Cleanup(func() { _ = ctrl.Stop() })

	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-timer", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	select {
	case <-d.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the timer retry never provisioned")
	}

	// The operator's retry, as RetryProvisionVolume does it.
	v := loadVolume(t, ts, "default", "data")
	if v.Status == types.VolumeStatusFailed || v.Status == types.VolumeStatusStalled {
		v.Status = types.VolumeStatusPending
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v, store.WithSource(store.EventSourceAPI)))
	}
	time.Sleep(200 * time.Millisecond)
	close(d.release)

	waitFor(t, 3*time.Second, func() error {
		if loadVolume(t, ts, "default", "data").Status != types.VolumeStatusAvailable {
			return errors.New("not yet available")
		}
		return nil
	})
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 2, d.calls(), "one failed attempt and one retry, no concurrent second retry")
}

// countingSnapDriver counts Snapshot calls.
type countingSnapDriver struct {
	*retryTestDriver
	mu sync.Mutex
	n  int
}

func (d *countingSnapDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{Snapshots: true}
}

func (d *countingSnapDriver) Snapshot(context.Context, driver.OpContext, driver.SnapshotRequest) (driver.SnapshotHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	return driver.SnapshotHandle("/tmp/" + d.name + "-snap"), nil
}

// A snapshot's Created event and a queued Update whose body still says
// Pending must lead to one Snapshot call, and the controller's own writes
// must carry its source.
func TestSnapshotController_StaleQueuedEventSnapshotsOnce(t *testing.T) {
	name := uniqueRetryDriverName("snap-once")
	d := &countingSnapDriver{retryTestDriver: &retryTestDriver{name: name}}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-snap-once", name)
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-snap-once", Handle: "h",
		Status: types.VolumeStatusAvailable, CreatedAt: time.Now().UTC(),
	}))
	pending := &types.Snapshot{ID: "s1", Name: "s1", Namespace: "default", SourceVolume: "data",
		Phase: types.SnapshotPhasePending, CreatedAt: time.Now().UTC()}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, "default", "s1", pending))
	events, err := ts.Watch(ctx, types.ResourceTypeSnapshot, "default")
	require.NoError(t, err)

	c := &snapshotController{store: ts, logger: log.NewLogger(), drivers: map[string]driver.Driver{}}
	// Each event has its own copy taken while the snapshot was Pending, as
	// two separate writes would.
	createdBody, staleBody := *pending, *pending
	created := store.WatchEvent{Type: store.WatchEventCreated, ResourceType: types.ResourceTypeSnapshot,
		Namespace: "default", Name: "s1", Resource: &createdBody}
	stale := store.WatchEvent{Type: store.WatchEventUpdated, ResourceType: types.ResourceTypeSnapshot,
		Namespace: "default", Name: "s1", Resource: &staleBody}
	require.NoError(t, c.handle(ctx, created))
	require.NoError(t, c.handle(ctx, stale))

	d.mu.Lock()
	n := d.n
	d.mu.Unlock()
	assert.Equal(t, 1, n, "the stale Pending event must not snapshot again")

	select {
	case ev := <-events:
		assert.Equal(t, store.EventSourceSnapshotController, ev.Source, "the controller tags its own writes")
		assert.True(t, c.isSelfUpdate(ev))
	case <-time.After(2 * time.Second):
		t.Fatal("no event for the controller's write")
	}
}

// Any write while the timer's retry is provisioning (a label edit, the
// binder, an adoption) is handled after the retry, against the row it
// leaves: no Provision runs alongside it.
func TestVolumeController_WriteDuringTimerRetryProvisionsOnce(t *testing.T) {
	name := uniqueRetryDriverName("timer-label")
	d := &timerRetryDriver{retryTestDriver: &retryTestDriver{name: name}, started: make(chan struct{}), release: make(chan struct{})}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-timer-label", name)
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger(),
		ProvisionBaseBackoff: 20 * time.Millisecond, ProvisionMaxBackoff: 20 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(ctx))
	t.Cleanup(func() { _ = ctrl.Stop() })

	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-timer-label", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	select {
	case <-d.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the timer retry never provisioned")
	}
	labelled := loadVolume(t, ts, "default", "data")
	labelled.Labels = map[string]string{"team": "data"}
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", labelled, store.WithSource(store.EventSourceAPI)))
	time.Sleep(200 * time.Millisecond)
	close(d.release)

	waitFor(t, 3*time.Second, func() error {
		if loadVolume(t, ts, "default", "data").Status != types.VolumeStatusAvailable {
			return errors.New("not yet available")
		}
		return nil
	})
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 2, d.calls(), "one failed attempt and the retry, nothing alongside it")
	assert.Equal(t, "data", loadVolume(t, ts, "default", "data").Labels["team"], "the label survives")
}

// A fired timer's ref can sit in the queue while an operator's retry runs,
// fails and arms a new timer. That stale ref must not provision: it would
// skip the new timer's backoff and leave the timer to fire again, counting
// one failure twice.
func TestVolumeController_StaleQueuedRetryIsDropped(t *testing.T) {
	name := uniqueRetryDriverName("stale-retry")
	d := &retryTestDriver{name: name, successHandle: "/tmp/" + name}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-stale", name)
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-stale", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusFailed, CreatedAt: time.Now().UTC(),
	}))
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger(),
		ProvisionBaseBackoff: time.Hour, ProvisionMaxBackoff: time.Hour}) // the timers never fire
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(ctx))
	t.Cleanup(func() { _ = ctrl.Stop() })
	c := ctrl.(*volumeController)
	key := volumeKey("default", "data")
	current := func() volumeRef {
		c.retryMu.Lock()
		defer c.retryMu.Unlock()
		return volumeRef{ns: "default", name: "data", timer: c.retryTimers[key]}
	}

	vol := loadVolume(t, ts, "default", "data")
	require.NoError(t, c.handleProvisionFail(ctx, vol, errors.New("first failure")))
	stale := current() // its timer fires; the ref waits in the queue
	require.NoError(t, c.handleProvisionFail(ctx, vol, errors.New("operator retry failed")))
	fresh := current()

	c.retryProvision(stale)
	assert.Zero(t, d.callCount(), "a superseded retry does not provision")
	c.retryMu.Lock()
	assert.Same(t, fresh.timer, c.retryTimers[key], "the new timer stays armed")
	assert.Equal(t, 2, c.retries[key])
	c.retryMu.Unlock()

	c.retryProvision(fresh)
	assert.Equal(t, 1, d.callCount())

	// A retry cleared (the volume deleted, say) after its timer fired.
	require.NoError(t, c.handleProvisionFail(ctx, vol, errors.New("another failure")))
	cleared := current()
	c.clearRetry(key)
	c.retryProvision(cleared)
	assert.Equal(t, 1, d.callCount(), "a cleared retry does not provision")
}

// Deleting a volume forgets its pending retry.
func TestVolumeController_DeleteClearsRetry(t *testing.T) {
	ts := store.NewTestStore()
	vol := &types.Volume{ID: "v1", Name: "data", Namespace: "default", Status: types.VolumeStatusProvisioning}
	require.NoError(t, ts.Create(context.Background(), types.ResourceTypeVolume, "default", "data", vol))
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger(),
		ProvisionBaseBackoff: time.Hour, ProvisionMaxBackoff: time.Hour})
	require.NoError(t, err)
	c := ctrl.(*volumeController)
	c.ctx = context.Background()
	require.NoError(t, c.handleProvisionFail(context.Background(), vol, errors.New("failure")))

	require.NoError(t, c.handleDeleted(context.Background(), vol))
	c.retryMu.Lock()
	defer c.retryMu.Unlock()
	assert.Empty(t, c.retryTimers)
	assert.Empty(t, c.retries)
}

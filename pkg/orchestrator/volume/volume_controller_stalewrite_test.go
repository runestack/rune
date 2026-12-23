package volume

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleWriteSetup stores a Pending volume and returns the controller plus the
// copy a reconcile would hold while Provision runs.
func staleWriteSetup(t *testing.T) (context.Context, *store.TestStore, *volumeController, *types.Volume) {
	t.Helper()
	ctx := context.Background()
	ts := store.NewTestStore()
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger()})
	require.NoError(t, err)
	vol := &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "local",
		Size: "1Gi", AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending,
		CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
	held := loadVolume(t, ts, vol.Namespace, vol.Name)
	return ctx, ts, ctrl.(*volumeController), held
}

// While Provision runs, a release adopts the volume and resizes it. The
// controller's write, made from the copy it read before provisioning, lands
// the handle and status without undoing either.
func TestUpdateStatus_KeepsWritesMadeSinceTheRead(t *testing.T) {
	ctx, ts, c, held := staleWriteSetup(t)

	owner := &types.OwnedBy{Release: "app", Namespace: "default", Manager: types.ManagerRuneset}
	adopted := loadVolume(t, ts, "default", "data")
	adopted.OwnedBy = owner
	adopted.Size = "2Gi"
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", adopted))

	held.Handle = "/var/lib/rune/v/default/data"
	held.DriverParameters = map[string]string{"k": "v"}
	require.NoError(t, c.updateStatus(ctx, held, types.VolumeStatusAvailable, "", "", withHandle, withDriverParameters))

	got := loadVolume(t, ts, "default", "data")
	assert.Equal(t, owner, got.OwnedBy, "the adopt survives")
	assert.Equal(t, "2Gi", got.Size, "the resize survives")
	assert.Equal(t, types.VolumeStatusAvailable, got.Status)
	assert.Equal(t, held.Handle, got.Handle)
	assert.Equal(t, map[string]string{"k": "v"}, got.DriverParameters)
	assert.Equal(t, owner, held.OwnedBy, "the in-memory copy is refreshed to what was stored")
}

// A status-only write does not touch the fields a reconcile did not set.
func TestUpdateStatus_WritesProvisionedFieldsOnlyWhenNamed(t *testing.T) {
	ctx, ts, c, held := staleWriteSetup(t)

	bound := loadVolume(t, ts, "default", "data")
	bound.Handle = "/already/there"
	bound.BoundNode = "node-a"
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", bound))

	require.NoError(t, c.updateStatus(ctx, held, types.VolumeStatusFailed, "Why", "because"))
	got := loadVolume(t, ts, "default", "data")
	assert.Equal(t, "/already/there", got.Handle)
	assert.Equal(t, "node-a", got.BoundNode)
	assert.Equal(t, types.VolumeStatusFailed, got.Status)
	assert.Equal(t, "Why", got.StatusReason)
}

// The resolved default class is written only where the record has none.
func TestUpdateStatus_FillsAnEmptyStorageClassOnly(t *testing.T) {
	ctx, ts, c, held := staleWriteSetup(t)

	cleared := loadVolume(t, ts, "default", "data")
	cleared.StorageClassName = ""
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", cleared))
	held.StorageClassName = "resolved"
	require.NoError(t, c.updateStatus(ctx, held, types.VolumeStatusProvisioning, "", ""))
	assert.Equal(t, "resolved", loadVolume(t, ts, "default", "data").StorageClassName)

	held.StorageClassName = "other"
	require.NoError(t, c.updateStatus(ctx, held, types.VolumeStatusProvisioning, "", ""))
	assert.Equal(t, "resolved", loadVolume(t, ts, "default", "data").StorageClassName, "a set class is not overwritten")
}

// A volume deleted while it provisions stays deleted: the write fails as
// not-found instead of bringing the row back. (The old whole-object write
// failed the same way; this guards it.)
func TestUpdateStatus_DoesNotResurrectADeletedVolume(t *testing.T) {
	ctx, ts, c, held := staleWriteSetup(t)
	require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, "default", "data"))

	held.Handle = "/leaked"
	err := c.updateStatus(ctx, held, types.VolumeStatusAvailable, "", "", withHandle)
	require.Error(t, err)
	assert.True(t, store.IsNotFoundError(err))
	var got types.Volume
	assert.Error(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "data", &got), "the row stays gone")
}

// restoreDriver restores from a snapshot to a fixed handle.
type restoreDriver struct{ *retryTestDriver }

func (d *restoreDriver) RestoreFromSnapshot(context.Context, driver.OpContext, driver.RestoreRequest) (driver.VolumeHandle, error) {
	return driver.VolumeHandle("/restored/" + d.name), nil
}

// A restore's handle reaches the store, like a provision's.
func TestVolumeController_RestoreWritesItsHandle(t *testing.T) {
	name := uniqueRetryDriverName("restore")
	d := &restoreDriver{&retryTestDriver{name: name}}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })
	ctx, _, ts, _ := setupVolumeControllerWithOptions(t, Options{})
	putStorageClass(t, ts, "sc-restore", name)
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, "default", "snap1", &types.Snapshot{
		Name: "snap1", Namespace: "default", Phase: types.SnapshotPhaseReady, Driver: name, Handle: "s1",
	}))

	// An init step left something where the snapshot's data now goes.
	handle := "/restored/" + name
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolumeInit, "", unfinishedInitName(handle), &unfinishedInit{
		Handle: handle, Initializing: map[string]types.VolumeInit{"default/db": {Dirs: map[string]types.DirInit{".": {}}}}}))

	vol := &types.Volume{
		ID: "v-restore", Name: "restored", Namespace: "default", StorageClassName: "sc-restore",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
		Parameters: map[string]string{types.RestoreFromSnapshotParam: "default/snap1"},
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
	require.Eventually(t, func() bool {
		return loadVolume(t, ts, "default", "restored").Status == types.VolumeStatusAvailable
	}, 3*time.Second, 10*time.Millisecond)
	got := loadVolume(t, ts, "default", "restored")
	assert.Equal(t, handle, got.Handle)
	assert.Empty(t, got.Initializing)
	require.Error(t, ts.Get(ctx, types.ResourceTypeVolumeInit, "", unfinishedInitName(handle), &unfinishedInit{}))
}

// The #336 path end to end: reconcile reads the volume, Provision runs for a
// while, and a release adopts and resizes the volume meanwhile. The reconcile
// runs without the watch loop, so no second reconcile can paper over its
// write.
func TestReconcile_ProvisionKeepsWritesMadeWhileItRan(t *testing.T) {
	name := uniqueRetryDriverName("gated")
	started, release := make(chan struct{}), make(chan struct{})
	d := &gatedDriver{
		retryTestDriver: &retryTestDriver{name: name, successHandle: "/tmp/" + name},
		started:         started,
		release:         release,
	}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })

	ctx := context.Background()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-gated", name)
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger()})
	require.NoError(t, err)
	c := ctrl.(*volumeController)

	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-gated", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	done := make(chan error, 1)
	go func() { done <- c.reconcile(ctx, loadVolume(t, ts, "default", "data")) }()
	<-started

	owner := &types.OwnedBy{Release: "app", Namespace: "default", Manager: types.ManagerRuneset}
	adopted := loadVolume(t, ts, "default", "data")
	adopted.OwnedBy = owner
	adopted.Size = "2Gi"
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", adopted))
	close(release)
	require.NoError(t, <-done)

	got := loadVolume(t, ts, "default", "data")
	assert.Equal(t, types.VolumeStatusAvailable, got.Status)
	assert.Equal(t, "/tmp/"+name, got.Handle)
	assert.Equal(t, owner, got.OwnedBy, "the adopt survives")
	assert.Equal(t, "2Gi", got.Size, "the resize survives")
}

// gatedDriver holds Provision until release is closed, standing in for a
// cloud driver whose provision takes minutes.
type gatedDriver struct {
	*retryTestDriver
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *gatedDriver) Provision(ctx context.Context, op driver.OpContext, req driver.ProvisionRequest) (driver.VolumeHandle, error) {
	d.once.Do(func() { close(d.started) })
	<-d.release
	return d.retryTestDriver.Provision(ctx, op, req)
}

// deletingDriver deletes its volume's row while provisioning, as an operator
// deleting a volume mid-provision would.
type deletingDriver struct {
	*retryTestDriver
	del func()
}

func (d *deletingDriver) Provision(ctx context.Context, op driver.OpContext, req driver.ProvisionRequest) (driver.VolumeHandle, error) {
	d.del()
	return d.retryTestDriver.Provision(ctx, op, req)
}

// A volume deleted mid-provision is provisioned once: this reconcile's own
// earlier Provisioning event is recognised as its own, and the volume is
// re-read before any reconcile, so the deleted row is not provisioned again.
func TestVolumeController_DeletedMidProvisionIsProvisionedOnce(t *testing.T) {
	name := uniqueRetryDriverName("deleting")
	ctx, _, ts, _ := setupVolumeControllerWithOptions(t, Options{})
	d := &deletingDriver{retryTestDriver: &retryTestDriver{name: name, successHandle: "/tmp/" + name}}
	d.del = func() { _ = ts.Delete(ctx, types.ResourceTypeVolume, "default", "gone") }
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })
	putStorageClass(t, ts, "sc-deleting", name)

	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "gone", &types.Volume{
		ID: "v-gone", Name: "gone", Namespace: "default", StorageClassName: "sc-deleting", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	require.Eventually(t, func() bool { return d.callCount() >= 1 }, 3*time.Second, 10*time.Millisecond)
	time.Sleep(300 * time.Millisecond) // room for a replayed event to provision again
	assert.Equal(t, 1, d.callCount(), "provisioned once")
}

// A class change that lands while the volume provisions under the old class
// leaves storage from the old class's driver. The write records it under that
// class, so delete reaches the right driver, and fails the volume.
func TestUpdateStatus_ClassChangedDuringProvisionFailsTheVolume(t *testing.T) {
	ctx, ts, c, held := staleWriteSetup(t)

	changed := loadVolume(t, ts, "default", "data")
	changed.StorageClassName = "fast"
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", changed))

	held.Handle = "/made/by/local"
	require.NoError(t, c.updateStatus(ctx, held, types.VolumeStatusAvailable, "", "", withHandle))
	got := loadVolume(t, ts, "default", "data")
	assert.Equal(t, types.VolumeStatusFailed, got.Status)
	assert.Equal(t, "StorageClassChanged", got.StatusReason)
	assert.Equal(t, "local", got.StorageClassName, "recorded under the class whose driver made it")
	assert.Equal(t, "/made/by/local", got.Handle, "the storage stays tracked")
}

// A class change that lands before reconcile's Provisioning write is picked
// up before anything is provisioned: the volume is made by the new class's
// driver, and the old one is never called.
func TestReconcile_ClassChangedBeforeProvisioningUsesTheNewClass(t *testing.T) {
	nameA := uniqueRetryDriverName("classA")
	dA := &retryTestDriver{name: nameA, successHandle: "/made/by/A"}
	driver.Register(nameA, func(map[string]any) (driver.Driver, error) { return dA, nil })
	nameB := uniqueRetryDriverName("classB")
	dB := &retryTestDriver{name: nameB, successHandle: "/made/by/B"}
	driver.Register(nameB, func(map[string]any) (driver.Driver, error) { return dB, nil })

	ctx := context.Background()
	ts := store.NewTestStore()
	putStorageClass(t, ts, "sc-a", nameA)
	putStorageClass(t, ts, "sc-b", nameB)
	ctrl, err := NewController(Options{Store: ts, Logger: log.NewLogger()})
	require.NoError(t, err)
	c := ctrl.(*volumeController)
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v1", Name: "data", Namespace: "default", StorageClassName: "sc-a", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
	}))
	held := loadVolume(t, ts, "default", "data")
	changed := loadVolume(t, ts, "default", "data")
	changed.StorageClassName = "sc-b"
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", changed))

	require.NoError(t, c.reconcile(ctx, held))
	got := loadVolume(t, ts, "default", "data")
	assert.Equal(t, types.VolumeStatusAvailable, got.Status)
	assert.Equal(t, "sc-b", got.StorageClassName)
	assert.Equal(t, "/made/by/B", got.Handle)
	assert.Equal(t, 0, dA.callCount(), "the old class's driver is never called")
	assert.Equal(t, 1, dB.callCount())
}

type fullTargetDriver struct {
	*retryTestDriver
	restores atomic.Int32
}

func (d *fullTargetDriver) RestoreFromSnapshot(context.Context, driver.OpContext, driver.RestoreRequest) (driver.VolumeHandle, error) {
	d.restores.Add(1)
	return "", fmt.Errorf("restore to /vols/x: %w", driver.ErrHasData)
}

func TestVolumeController_RestoreOverDataIsNotRetried(t *testing.T) {
	name := uniqueRetryDriverName("full")
	d := &fullTargetDriver{retryTestDriver: &retryTestDriver{name: name}}
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return d, nil })
	ctx, _, ts, _ := setupVolumeControllerWithOptions(t, Options{})
	putStorageClass(t, ts, "sc-full", name)
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, "default", "snap1", &types.Snapshot{
		Name: "snap1", Namespace: "default", Phase: types.SnapshotPhaseReady, Driver: name, Handle: "s1",
	}))
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "restored", &types.Volume{
		ID: "v-restore", Name: "restored", Namespace: "default", StorageClassName: "sc-full",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
		Parameters: map[string]string{types.RestoreFromSnapshotParam: "default/snap1"},
	}))
	require.Eventually(t, func() bool {
		return loadVolume(t, ts, "default", "restored").Status == types.VolumeStatusFailed
	}, 3*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	got := loadVolume(t, ts, "default", "restored")
	assert.Equal(t, types.VolumeStatusFailed, got.Status)
	assert.Equal(t, types.VolumeReasonTargetHasData, got.StatusReason)
	assert.Contains(t, got.Message, "/vols/x")
	assert.Contains(t, got.Message, "rune volume retry-provision restored -n default")
	assert.Empty(t, got.Handle)
	assert.EqualValues(t, 1, d.restores.Load())
}

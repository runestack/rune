package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/storage/driver/local"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// restoreFixture runs the controller with the real local driver. Its snapshot
// "s1" has one file, "row", that says "old".
type restoreFixture struct {
	t         *testing.T
	ctx       context.Context
	st        *store.TestStore
	row       string
	restoring func()                      // runs before each restore
	writing   func(context.Context) error // runs before each write of the controller, which fails with its error
	c         Controller
	log       *log.TestLogger
}

type hookedStore struct {
	*store.TestStore
	f *restoreFixture
}

func (s hookedStore) UpdateFunc(ctx context.Context, resourceType types.ResourceType, namespace, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if s.f.writing != nil {
		if err := s.f.writing(ctx); err != nil {
			return err
		}
	}
	return s.TestStore.UpdateFunc(ctx, resourceType, namespace, name, target, mutate, opts...)
}

type hookedLocal struct {
	driver.Driver
	name string
	f    *restoreFixture
}

func (d *hookedLocal) Name() string { return d.name }

func (d *hookedLocal) RestoreFromSnapshot(ctx context.Context, opctx driver.OpContext, req driver.RestoreRequest) (driver.VolumeHandle, error) {
	if d.f.restoring != nil {
		d.f.restoring()
	}
	return d.Driver.RestoreFromSnapshot(ctx, opctx, req)
}

func newRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	root := t.TempDir()
	f := &restoreFixture{t: t, ctx: context.Background(), st: store.NewTestStore(), row: filepath.Join(root, "default", "db", "row")}
	d, err := driver.New(local.DriverNameLocal, map[string]any{"localVolumeRoot": root})
	require.NoError(t, err)
	name := uniqueRetryDriverName("hooked-local")
	driver.Register(name, func(map[string]any) (driver.Driver, error) { return &hookedLocal{d, name, f}, nil })
	putStorageClass(t, f.st, "sc", name)
	snap := filepath.Join(root, ".snapshots", "default", "s1")
	require.NoError(t, os.MkdirAll(snap, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(snap, "row"), []byte("old"), 0o600))
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeSnapshot, "default", "s1", &types.Snapshot{
		Name: "s1", Namespace: "default", Phase: types.SnapshotPhaseReady, Driver: name, Handle: snap}))
	f.log = log.NewTestLogger()
	f.c, err = NewController(Options{Store: hookedStore{f.st, f}, Logger: f.log, ReclaimRetryInterval: 50 * time.Millisecond})
	require.NoError(t, err)
	f.c.(*volumeController).logger = f.log
	require.NoError(t, f.c.Start(f.ctx))
	t.Cleanup(func() { _ = f.c.Stop() })
	return f
}

func (f *restoreFixture) create(policy types.ReclaimPolicy, owner string) {
	f.t.Helper()
	require.NoError(f.t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", "db", &types.Volume{
		ID: "db", Name: "db", Namespace: "default", StorageClassName: "sc", AccessMode: types.AccessModeRWO, OwnerService: owner,
		ReclaimPolicy: policy, Status: types.VolumeStatusPending, CreatedAt: time.Now().UTC(),
		Parameters: map[string]string{types.RestoreFromSnapshotParam: "default/s1"}}))
}

func (f *restoreFixture) delete() {
	f.t.Helper()
	require.NoError(f.t, f.st.Delete(f.ctx, types.ResourceTypeVolume, "default", "db"))
}

func (f *restoreFixture) waitFor(status types.VolumeStatus) *types.Volume {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return loadVolume(f.t, f.st, "default", "db").Status == status }, 5*time.Second, 5*time.Millisecond)
	return loadVolume(f.t, f.st, "default", "db")
}

func (f *restoreFixture) requireRow(want string) {
	f.t.Helper()
	got, err := os.ReadFile(f.row)
	require.NoError(f.t, err)
	require.Equal(f.t, want, string(got))
}

// A service that is cast again finds the data that retain kept.
func TestRestore_KeepsRetainedData(t *testing.T) {
	for owner, want := range map[string]string{
		"default/api": "cast without the parameter rune.io/restoreFromSnapshot, delete this volume, which leaves the data in place, and run `rune restart api -n default`",
		"":            "create it again without the parameter rune.io/restoreFromSnapshot",
	} {
		f := newRestoreFixture(t)
		f.create(types.ReclaimPolicyRetain, owner)
		f.waitFor(types.VolumeStatusAvailable)
		f.requireRow("old")
		require.NoError(t, os.WriteFile(f.row, []byte("new"), 0o600))
		f.delete()
		f.create(types.ReclaimPolicyRetain, owner)
		v := f.waitFor(types.VolumeStatusFailed)
		require.Equal(t, types.VolumeReasonTargetHasData, v.StatusReason)
		require.Contains(t, v.Message, "rune volume retry-provision db -n default")
		require.Contains(t, v.Message, want)
		require.Empty(t, v.Handle)
		f.requireRow("new")

		// As the message says, deleting the volume leaves the data.
		f.delete()
		time.Sleep(20 * time.Millisecond)
		f.requireRow("new")
	}
}

func TestRestore_VolumeDeletedMeanwhile(t *testing.T) {
	f := newRestoreFixture(t)
	restored := make(chan struct{})
	f.restoring = func() {
		f.restoring = func() { close(restored) }
		f.delete()
	}
	f.create(types.ReclaimPolicyRetain, "")
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(f.row)), ".restores"))
		return err == nil
	}, 5*time.Second, time.Millisecond)
	f.create(types.ReclaimPolicyRetain, "")
	<-restored
	f.waitFor(types.VolumeStatusAvailable)
	f.requireRow("old")
}

// The new volume is there before the earlier restore could be recorded. It gets
// a restore of its own.
func TestRestore_VolumeMadeAgainMeanwhile(t *testing.T) {
	f := newRestoreFixture(t)
	var restores atomic.Int32
	f.restoring = func() {
		if restores.Add(1) == 1 {
			f.delete()
			f.create(types.ReclaimPolicyRetain, "")
		}
	}
	f.create(types.ReclaimPolicyRetain, "")
	f.waitFor(types.VolumeStatusAvailable)
	require.EqualValues(t, 2, restores.Load())
	f.requireRow("old")
}

// The storage of a deleted volume is deleted only once no instance uses it.
func TestRestore_WaitsForTheDeleteOfAnEarlierVolume(t *testing.T) {
	f := newRestoreFixture(t)
	f.create(types.ReclaimPolicyDelete, "")
	f.waitFor(types.VolumeStatusAvailable)
	require.NoError(t, os.WriteFile(f.row, []byte("new"), 0o600))
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeInstance, "default", "i1", &types.Instance{ID: "i1", Name: "i1", Namespace: "default",
		Status: types.InstanceStatusRunning, Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{{Name: "d", VolumeName: "db", VolumeNamespace: "default"}}}}))
	f.delete()
	f.create(types.ReclaimPolicyDelete, "")
	v := f.waitFor(types.VolumeStatusFailed)
	require.Contains(t, v.Message, "deleted once no instance uses it")
	require.NotContains(t, v.Message, "leaves the data in place")
	f.requireRow("new")

	require.NoError(t, f.st.Delete(f.ctx, types.ResourceTypeInstance, "default", "i1"))
	f.waitFor(types.VolumeStatusAvailable)
	f.requireRow("old")
}

// The copy itself can fill the disk.
func TestRestore_FullDisk(t *testing.T) {
	start := func(t *testing.T) (*restoreFixture, *atomic.Uint64) {
		var free atomic.Uint64
		f, guard := newRestoreFixture(t), store.NewTestDiskGuard(&free)
		f.restoring = func() {
			free.Store(100)
			f.writing = guard.AwaitWrite
		}
		f.create(types.ReclaimPolicyDelete, "")
		require.Eventually(t, func() bool { _, err := os.Stat(f.row); return err == nil }, 5*time.Second, time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, types.VolumeStatusProvisioning, loadVolume(t, f.st, "default", "db").Status)
		return f, &free
	}
	t.Run("is recorded once there is space", func(t *testing.T) {
		f, free := start(t)
		free.Store(2000)
		require.NotEmpty(t, f.waitFor(types.VolumeStatusAvailable).Handle)
		f.requireRow("old")
	})
	t.Run("runed stops first", func(t *testing.T) {
		f, _ := start(t)
		require.NoError(t, f.c.Stop())
		f.requireRow("old")
		require.True(t, f.log.AssertLoggedWithField(log.ErrorLevel, "could not record it", "handle", filepath.Dir(f.row)))
	})
}

// Badger's own errors can say "not found" too. The volume is still there then.
func TestRestore_KeepsTheCopyIfTheStoreFails(t *testing.T) {
	f := newRestoreFixture(t)
	f.restoring = func() {
		f.writing = func(context.Context) error { return errors.New("value log file 3 not found") }
	}
	f.create(types.ReclaimPolicyDelete, "")
	require.Eventually(t, func() bool { return f.log.AssertLogged(log.ErrorLevel, "could not record it") }, 5*time.Second, time.Millisecond)
	f.requireRow("old")
}

func TestRestore_StopsBeforeTheDiskIsFull(t *testing.T) {
	f := newRestoreFixture(t)
	c := f.c.(*volumeController)
	require.NoError(t, c.Stop())
	low := &lowDisk{TestStore: f.st}
	low.free.Store(511)
	c.store = low
	f.create(types.ReclaimPolicyRetain, "")
	require.NoError(t, c.reconcile(f.ctx, loadVolume(t, f.st, "default", "db")))
	v := loadVolume(t, f.st, "default", "db")
	require.Equal(t, types.VolumeReasonProvisionFailedWillRetry, v.StatusReason)
	require.Contains(t, v.Message, "not enough disk space")
	require.NoFileExists(t, f.row)

	low.free.Store(513)
	v.Status = types.VolumeStatusPending
	require.NoError(t, c.reconcile(f.ctx, v))
	f.requireRow("old")
}

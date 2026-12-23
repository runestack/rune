package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/storage/driver/local"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// setupSnapshotController wires a SnapshotController against an in-memory
// store and the in-tree "local" driver pointed at a temp directory.
func setupSnapshotController(t *testing.T) (context.Context, *store.TestStore, SnapshotController, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ts := store.NewTestStore()
	root := t.TempDir()
	snapRoot := filepath.Join(root, ".snapshots")
	ctrl, err := NewSnapshotController(SnapshotOptions{
		Store:  ts,
		Logger: log.NewLogger(),
		DriverConfigs: map[string]map[string]any{
			local.DriverNameLocal: {
				"localVolumeRoot": root,
				"snapshotRoot":    snapRoot,
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(ctx))
	t.Cleanup(func() {
		_ = ctrl.Stop()
		cancel()
	})
	return ctx, ts, ctrl, snapRoot
}

func loadSnapshot(t *testing.T, s *store.TestStore, ns, name string) *types.Snapshot {
	t.Helper()
	var snap types.Snapshot
	require.NoError(t, s.Get(context.Background(), types.ResourceTypeSnapshot, ns, name, &snap))
	return &snap
}

func snapshotMissing(t *testing.T, s *store.TestStore, ns, name string) error {
	t.Helper()
	var snap types.Snapshot
	err := s.Get(context.Background(), types.ResourceTypeSnapshot, ns, name, &snap)
	if err == nil {
		return errors.New("snapshot still exists")
	}
	return nil
}

// seedProvisionedVolume writes a Volume row already in Available state
// with a real on-disk handle so the snapshot driver can copytree it.
func seedProvisionedVolume(t *testing.T, ts *store.TestStore, ns, name, scName, root string) *types.Volume {
	t.Helper()
	dir := filepath.Join(root, ns, name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data.txt"), []byte("hello"), 0o644))
	vol := &types.Volume{
		ID:               "vol-" + name,
		Name:             name,
		Namespace:        ns,
		StorageClassName: scName,
		Size:             "1Mi",
		AccessMode:       types.AccessModeRWO,
		ReclaimPolicy:    types.ReclaimPolicyDelete,
		Status:           types.VolumeStatusAvailable,
		Handle:           dir,
		CreatedAt:        time.Now().UTC(),
	}
	require.NoError(t, ts.Create(context.Background(), types.ResourceTypeVolume, ns, name, vol))
	return vol
}

func TestSnapshotController_PendingToReady(t *testing.T) {
	ctx, ts, _, snapRoot := setupSnapshotController(t)
	putStorageClass(t, ts, "sc-snap", local.DriverNameLocal)
	// The local driver only snapshots directories inside its own root.
	seedProvisionedVolume(t, ts, "default", "data", "sc-snap", filepath.Dir(snapRoot))

	snap := &types.Snapshot{
		ID:           "snap-1",
		Name:         "snap1",
		Namespace:    "default",
		SourceVolume: "data",
		Phase:        types.SnapshotPhasePending,
		CreatedAt:    time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))

	waitFor(t, 3*time.Second, func() error {
		got := loadSnapshot(t, ts, snap.Namespace, snap.Name)
		if got.Phase != types.SnapshotPhaseReady {
			return errors.New("not ready: " + string(got.Phase))
		}
		if got.Handle == "" {
			return errors.New("handle empty")
		}
		return nil
	})
}

func TestSnapshotController_FailsOnMissingSourceVolume(t *testing.T) {
	ctx, ts, _, _ := setupSnapshotController(t)
	putStorageClass(t, ts, "sc-snap", local.DriverNameLocal)

	snap := &types.Snapshot{
		ID:           "snap-2",
		Name:         "snap2",
		Namespace:    "default",
		SourceVolume: "ghost",
		Phase:        types.SnapshotPhasePending,
		CreatedAt:    time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))

	waitFor(t, 2*time.Second, func() error {
		got := loadSnapshot(t, ts, snap.Namespace, snap.Name)
		if got.Phase != types.SnapshotPhaseFailed {
			return errors.New("not failed: " + string(got.Phase))
		}
		if got.Reason != "SourceVolumeMissing" {
			return errors.New("reason: " + got.Reason)
		}
		return nil
	})
}

func TestSnapshotController_DeletingDrivesDriverThenRemovesRow(t *testing.T) {
	ctx, ts, _, snapRoot := setupSnapshotController(t)
	putStorageClass(t, ts, "sc-snap", local.DriverNameLocal)
	seedProvisionedVolume(t, ts, "default", "data", "sc-snap", filepath.Dir(snapRoot))

	snap := &types.Snapshot{
		ID:           "snap-3",
		Name:         "snap3",
		Namespace:    "default",
		SourceVolume: "data",
		Phase:        types.SnapshotPhasePending,
		CreatedAt:    time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))

	// Wait for Ready + on-disk snapshot tree.
	var ready *types.Snapshot
	waitFor(t, 3*time.Second, func() error {
		got := loadSnapshot(t, ts, snap.Namespace, snap.Name)
		if got.Phase != types.SnapshotPhaseReady {
			return errors.New("not ready: " + string(got.Phase))
		}
		ready = got
		return nil
	})
	if _, err := os.Stat(ready.Handle); err != nil {
		t.Fatalf("snapshot dir missing: %v", err)
	}
	if rel, err := filepath.Rel(snapRoot, ready.Handle); err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("snapshot handle %q not under root %q (rel=%q err=%v)", ready.Handle, snapRoot, rel, err)
	}

	// Flip to Deleting; controller must call DeleteSnapshot and remove the row.
	ready.Phase = types.SnapshotPhaseDeleting
	require.NoError(t, ts.Update(ctx, types.ResourceTypeSnapshot, ready.Namespace, ready.Name, ready))

	waitFor(t, 2*time.Second, func() error {
		return snapshotMissing(t, ts, snap.Namespace, snap.Name)
	})
	if _, err := os.Stat(ready.Handle); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot dir to be removed, stat err=%v", err)
	}
}

func waitForPhase(t *testing.T, ts *store.TestStore, name string, phase types.SnapshotPhase) *types.Snapshot {
	t.Helper()
	var got *types.Snapshot
	waitFor(t, 3*time.Second, func() error {
		if got = loadSnapshot(t, ts, "default", name); got.Phase != phase {
			return errors.New("phase: " + string(got.Phase) + " " + got.Message)
		}
		return nil
	})
	return got
}

func pendingSnapshot(name string) *types.Snapshot {
	return &types.Snapshot{ID: name, Name: name, Namespace: "default", SourceVolume: "data", Phase: types.SnapshotPhasePending}
}

func deleteSnapshot(t *testing.T, ts *store.TestStore, name string) {
	t.Helper()
	require.NoError(t, repos.NewSnapshotRepo(ts).UpdateFunc(context.Background(), "default", name, func(s *types.Snapshot) error {
		s.Phase = types.SnapshotPhaseDeleting
		return nil
	}))
}

func TestSnapshotController_DeletesAFailedSnapshot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	ctx, ts, _, snapRoot := setupSnapshotController(t)
	other := filepath.Join(snapRoot, "default", "failed", "row")
	stuck := filepath.Join(snapRoot, "default", ".unfinished", "failed", "deleted", "stuck")
	for _, file := range []string{other, filepath.Join(stuck, "file")} {
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, nil, 0o600))
	}
	snap := pendingSnapshot("failed")
	snap.Phase, snap.Driver = types.SnapshotPhaseFailed, local.DriverNameLocal
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	require.NoError(t, os.Chmod(stuck, 0o500))

	deleteSnapshot(t, ts, "failed")
	got := waitForPhase(t, ts, "failed", types.SnapshotPhaseFailed)
	require.Equal(t, "DeleteSnapshotFailed", got.Reason)
	require.Contains(t, got.Message, "permission denied")
	require.Contains(t, got.Message, "rune snapshot delete failed -n default --abandon-storage")

	require.NoError(t, os.Chmod(stuck, 0o700))
	deleteSnapshot(t, ts, "failed")
	waitFor(t, 3*time.Second, func() error { return snapshotMissing(t, ts, "default", "failed") })
	require.NoDirExists(t, filepath.Join(snapRoot, "default", ".unfinished"))
	require.FileExists(t, other)
}

func TestSnapshotController_DeletesAFailedSnapshotWithoutADriver(t *testing.T) {
	ctx, ts, _, _ := setupSnapshotController(t)
	for name, driverName := range map[string]string{"none": "", "unknown": "gone", "others": local.DriverNameLocalHost} {
		snap := pendingSnapshot(name)
		snap.Phase, snap.Driver = types.SnapshotPhaseFailed, driverName
		require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
		deleteSnapshot(t, ts, name)
		waitFor(t, 3*time.Second, func() error { return snapshotMissing(t, ts, "default", name) })
	}
}

func TestSnapshotController_CleansUpAtStart(t *testing.T) {
	root := t.TempDir()
	half := filepath.Join(root, ".snapshots", "default", ".unfinished", "cut-off", "new", "half")
	require.NoError(t, os.MkdirAll(half, 0o750))
	ts := store.NewTestStore()
	snap := pendingSnapshot("cut-off")
	snap.Phase, snap.Driver = types.SnapshotPhaseCreating, local.DriverNameLocal
	require.NoError(t, ts.Create(context.Background(), types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	ctrl, err := NewSnapshotController(SnapshotOptions{Store: ts, Logger: log.NewLogger(),
		DriverConfigs: map[string]map[string]any{local.DriverNameLocal: {"localVolumeRoot": root}}})
	require.NoError(t, err)
	require.NoError(t, ctrl.Start(context.Background()))
	defer func() { _ = ctrl.Stop() }()
	waitFor(t, 3*time.Second, func() error {
		if _, err := os.Stat(filepath.Join(root, ".snapshots", "default", ".unfinished")); !os.IsNotExist(err) {
			return errors.New("still there")
		}
		return nil
	})
}

// slowSnapshotDriver lets a test act while a snapshot is being taken.
type slowSnapshotDriver struct {
	driver.Driver
	started, goOn chan struct{}
}

func (d *slowSnapshotDriver) Snapshot(ctx context.Context, opctx driver.OpContext, req driver.SnapshotRequest) (driver.SnapshotHandle, error) {
	d.started <- struct{}{}
	<-d.goOn
	return d.Driver.Snapshot(ctx, opctx, req)
}

func TestSnapshotController_DeletedWhileItIsTaken(t *testing.T) {
	ctx, ts, ctrl, snapRoot := setupSnapshotController(t)
	putStorageClass(t, ts, "sc-snap", local.DriverNameLocal)
	seedProvisionedVolume(t, ts, "default", "data", "sc-snap", filepath.Dir(snapRoot))
	c := ctrl.(*snapshotController)
	real, err := c.driverFor(local.DriverNameLocal)
	require.NoError(t, err)
	slow := &slowSnapshotDriver{Driver: real, started: make(chan struct{}), goOn: make(chan struct{})}
	c.driverMu.Lock()
	c.drivers[local.DriverNameLocal] = slow
	c.driverMu.Unlock()

	snap := pendingSnapshot("nightly")
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	<-slow.started
	require.Equal(t, types.SnapshotPhaseCreating, loadSnapshot(t, ts, "default", "nightly").Phase)
	deleteSnapshot(t, ts, "nightly")
	slow.goOn <- struct{}{}
	waitFor(t, 3*time.Second, func() error { return snapshotMissing(t, ts, "default", "nightly") })
	require.NoDirExists(t, filepath.Join(snapRoot, "default", "nightly"))
}

// idleSnapshotController is one that a test calls itself. Its volume is default/data.
func idleSnapshotController(t *testing.T) (*snapshotController, *store.TestStore, string) {
	t.Helper()
	ts, root := store.NewTestStore(), t.TempDir()
	ctrl, err := NewSnapshotController(SnapshotOptions{Store: ts, Logger: log.NewLogger(),
		DriverConfigs: map[string]map[string]any{local.DriverNameLocal: {"localVolumeRoot": root}}})
	require.NoError(t, err)
	putStorageClass(t, ts, "sc-snap", local.DriverNameLocal)
	seedProvisionedVolume(t, ts, "default", "data", "sc-snap", root)
	return ctrl.(*snapshotController), ts, filepath.Join(root, ".snapshots", "default")
}

// The delete comes after the controller has read the snapshot, and before it
// saves anything.
func TestSnapshotController_DeletedBeforeItIsTaken(t *testing.T) {
	for name, volume := range map[string]string{"would work": "data", "would fail": "ghost"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c, ts, dir := idleSnapshotController(t)
			snap := pendingSnapshot("nightly")
			snap.SourceVolume = volume
			require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
			deleteSnapshot(t, ts, "nightly")
			require.NoError(t, c.create(ctx, snap))
			require.Equal(t, types.SnapshotPhaseDeleting, loadSnapshot(t, ts, "default", "nightly").Phase)
			require.NoDirExists(t, dir)
			require.NoError(t, c.takeUp(ctx, "default", "nightly"))
			require.NoError(t, snapshotMissing(t, ts, "default", "nightly"))
		})
	}
}

func TestSnapshotController_NoStepOfTakingItEndsADelete(t *testing.T) {
	ctx := context.Background()
	c, ts, _ := idleSnapshotController(t)
	snap := pendingSnapshot("nightly")
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	deleteSnapshot(t, ts, "nightly")
	snap.Handle = "snap-1"
	for _, phase := range []types.SnapshotPhase{types.SnapshotPhaseCreating, types.SnapshotPhaseReady, types.SnapshotPhaseFailed} {
		require.NoError(t, c.saveCreate(ctx, snap, phase, "Reason", "message"))
		got := loadSnapshot(t, ts, "default", "nightly")
		require.Equal(t, types.SnapshotPhaseDeleting, got.Phase)
		require.Equal(t, "snap-1", got.Handle)
		require.Empty(t, got.Reason+got.Message)
	}
}

// Its record was dropped, and there is a new snapshot of that name.
func TestSnapshotController_LeavesANewSnapshotOfThatNameAlone(t *testing.T) {
	ctx := context.Background()
	c, ts, _ := idleSnapshotController(t)
	stored := pendingSnapshot("nightly")
	stored.ID = "new"
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, stored.Namespace, stored.Name, stored))
	gone := pendingSnapshot("nightly")
	gone.Driver, gone.Handle = local.DriverNameLocal, "snap-1"
	require.ErrorIs(t, c.saveCreate(ctx, gone, types.SnapshotPhaseReady, "", ""), store.ErrNotFound)
	require.NoError(t, c.deleteFailed(ctx, gone, "Reason", errors.New("no")))
	require.NoError(t, c.removeRow(ctx, gone))
	got := loadSnapshot(t, ts, "default", "nightly")
	require.Equal(t, types.SnapshotPhasePending, got.Phase)
	require.Empty(t, got.Handle)
}

func TestSnapshotController_GoesOnWithDeletionsAtStart(t *testing.T) {
	ctx := context.Background()
	c, ts, dir := idleSnapshotController(t)
	for name, phase := range map[string]types.SnapshotPhase{"deleting": types.SnapshotPhaseDeleting, "ready": types.SnapshotPhaseReady} {
		snap := pendingSnapshot(name)
		snap.Phase, snap.Driver, snap.Handle = phase, local.DriverNameLocal, filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(snap.Handle, 0o750))
		require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	}
	require.NoError(t, c.Start(ctx))
	defer func() { _ = c.Stop() }()
	waitFor(t, 3*time.Second, func() error { return snapshotMissing(t, ts, "default", "deleting") })
	require.NoDirExists(t, filepath.Join(dir, "deleting"))
	require.DirExists(t, filepath.Join(dir, "ready"))
	require.Equal(t, types.SnapshotPhaseReady, loadSnapshot(t, ts, "default", "ready").Phase)
}

// notingDriver has something to say about every snapshot.
type notingDriver struct{ driver.Driver }

func (d notingDriver) Snapshot(ctx context.Context, opctx driver.OpContext, req driver.SnapshotRequest) (driver.SnapshotHandle, error) {
	req.Note("OwnersNotKept", "owners aren't kept")
	return d.Driver.Snapshot(ctx, opctx, req)
}

func TestSnapshotController_KeepsTheDriversNote(t *testing.T) {
	ctx := context.Background()
	c, ts, _ := idleSnapshotController(t)
	real, err := c.driverFor(local.DriverNameLocal)
	require.NoError(t, err)
	c.drivers[local.DriverNameLocal] = notingDriver{real}
	snap := pendingSnapshot("nightly")
	require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	require.NoError(t, c.takeUp(ctx, "default", "nightly"))
	got := loadSnapshot(t, ts, "default", "nightly")
	require.Equal(t, types.SnapshotPhaseReady, got.Phase)
	require.Equal(t, "OwnersNotKept", got.Reason)
	require.Equal(t, "owners aren't kept", got.Message)
}

func TestSnapshotController_LeavesOutAPipe(t *testing.T) {
	ts := store.NewTestStore()
	root := t.TempDir()
	ctrl, err := NewSnapshotController(SnapshotOptions{Store: ts, Logger: log.NewTestLogger(),
		DriverConfigs: map[string]map[string]any{local.DriverNameLocal: {"localVolumeRoot": root}}})
	require.NoError(t, err)
	logs := ctrl.(*snapshotController).logger.(*log.TestLogger)
	require.NoError(t, ctrl.Start(context.Background()))
	defer func() { _ = ctrl.Stop() }()
	putStorageClass(t, ts, "sc-snap", local.DriverNameLocal)
	vol := seedProvisionedVolume(t, ts, "default", "data", "sc-snap", root)
	require.NoError(t, syscall.Mkfifo(filepath.Join(vol.Handle, "pipe"), 0o600))
	snap := pendingSnapshot("nightly")
	require.NoError(t, ts.Create(context.Background(), types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
	ready := waitForPhase(t, ts, "nightly", types.SnapshotPhaseReady)
	files, err := os.ReadDir(ready.Handle)
	require.NoError(t, err)
	require.Len(t, files, 1)
	entries := logs.GetEntries()
	at := slices.IndexFunc(entries, func(e log.TestEntry) bool { return e.Message == "Snapshot leaves out pipes, sockets and devices" })
	require.GreaterOrEqual(t, at, 0)
	require.Equal(t, log.WarnLevel, entries[at].Level)
	require.Subset(t, entries[at].Fields, []log.Field{log.Str("namespace", "default"), log.Str("name", "nightly"), log.Int("files", 1)})
}

// lowDisk is a store whose disk has as many MB free as free says.
type lowDisk struct {
	*store.TestStore
	free atomic.Uint64
}

func (s *lowDisk) Disk() *store.DiskGuard { return store.NewTestDiskGuard(&s.free) }

func TestSnapshotController_StopsBeforeTheDiskIsFull(t *testing.T) {
	ctx := context.Background()
	c, ts, dir := idleSnapshotController(t)
	low := &lowDisk{TestStore: ts}
	c.store = low
	for name, free := range map[string]uint64{"no-room": 511, "room": 513} {
		low.free.Store(free)
		snap := pendingSnapshot(name)
		require.NoError(t, ts.Create(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, snap))
		require.NoError(t, c.takeUp(ctx, "default", name))
	}
	require.Equal(t, types.SnapshotPhaseReady, loadSnapshot(t, ts, "default", "room").Phase)
	failed := loadSnapshot(t, ts, "default", "no-room")
	require.Equal(t, types.SnapshotPhaseFailed, failed.Phase)
	require.Contains(t, failed.Message, "not enough disk space")
	require.NoDirExists(t, filepath.Join(dir, "no-room"))
}

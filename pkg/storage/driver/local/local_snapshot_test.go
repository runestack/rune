package local_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type snapshotFixture struct {
	d      driver.Driver
	volume driver.OpContext
	handle driver.VolumeHandle
	snap   *types.Snapshot
	root   string // of the namespace's snapshots
}

func newSnapshotFixture(t *testing.T) *snapshotFixture {
	t.Helper()
	d, root := newManagedDriver(t)
	volume := driver.OpContext{Volume: &types.Volume{Name: "src", Namespace: "default", AccessMode: types.AccessModeRWO}}
	handle, err := d.Provision(context.Background(), volume, driver.ProvisionRequest{})
	require.NoError(t, err)
	f := &snapshotFixture{d: d, volume: volume, handle: handle, root: filepath.Join(root, ".snapshots", "default"),
		snap: &types.Snapshot{Name: "nightly", Namespace: "default", SourceVolume: "src"}}
	f.write(t, filepath.Join(string(handle), "row"), "now")
	return f
}

func (f *snapshotFixture) write(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func (f *snapshotFixture) take() (string, error) {
	h, err := f.d.Snapshot(context.Background(), f.volume, driver.SnapshotRequest{Handle: f.handle, Snapshot: f.snap})
	return string(h), err
}

func (f *snapshotFixture) path(elem ...string) string {
	return filepath.Join(append([]string{f.root}, elem...)...)
}

// unreadable makes every copy of the volume fail, after it has copied "row".
func (f *snapshotFixture) unreadable(t *testing.T) (undo func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	locked := filepath.Join(string(f.handle), "z-locked")
	f.write(t, locked, "x")
	require.NoError(t, os.Chmod(locked, 0))
	return func() { require.NoError(t, os.Remove(locked)) }
}

func assertFiles(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if len(want) > 0 {
		require.NoError(t, err)
	}
	got := []string{}
	for _, e := range entries {
		got = append(got, e.Name())
	}
	assert.ElementsMatch(t, want, got)
}

func TestSnapshot_FailedCopyLeavesNothing(t *testing.T) {
	f := newSnapshotFixture(t)
	undo := f.unreadable(t)
	_, err := f.take()
	require.ErrorContains(t, err, "z-locked")
	assertFiles(t, f.root)

	undo()
	dir, err := f.take()
	require.NoError(t, err)
	assertFiles(t, dir, "row")
	assertFiles(t, f.root, "nightly")
}

// Older versions left the files of a failed snapshot under its name. It can also
// be a good snapshot whose record got lost.
func TestSnapshot_ReplacesWhatIsThere(t *testing.T) {
	f := newSnapshotFixture(t)
	f.write(t, f.path("nightly", "deleted-since"), "old")

	undo := f.unreadable(t)
	_, err := f.take()
	require.Error(t, err)
	assertFiles(t, f.path("nightly"), "deleted-since")
	assertFiles(t, f.root, "nightly")

	undo()
	dir, err := f.take()
	require.NoError(t, err)
	assertFiles(t, dir, "row")
	assertFiles(t, f.root, "nightly")
}

func TestSnapshot_AfterAnInterruptedOne(t *testing.T) {
	f := newSnapshotFixture(t)
	f.write(t, f.path(".unfinished", "nightly", "new", "half"), "x")
	dir, err := f.take()
	require.NoError(t, err)
	assertFiles(t, dir, "row")
	assertFiles(t, f.root, "nightly")
}

// The old snapshot is moved away as a whole, not deleted before the new one is there.
func TestSnapshot_ReplacesWhatItCannotDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	f := newSnapshotFixture(t)
	f.write(t, f.path("nightly", "stuck", "file"), "x")
	require.NoError(t, os.Chmod(f.path("nightly", "stuck"), 0o500))
	dir, err := f.take()
	require.NoError(t, err)
	assertFiles(t, dir, "row")
	require.NoError(t, os.Chmod(f.path(".unfinished", "nightly", "old", "stuck"), 0o700))
}

// as returns d as the optional interface T, which it has to have.
func as[T any](t *testing.T, d driver.Driver) T {
	t.Helper()
	v, ok := driver.As[T](d)
	require.True(t, ok)
	return v
}

func TestCleanUpSnapshots(t *testing.T) {
	for name, tc := range map[string]struct {
		there, want []string
	}{
		"during the copy":              {[]string{".unfinished/nightly/new/half"}, nil},
		"during the copy, old there":   {[]string{".unfinished/nightly/new/half", "nightly/old"}, []string{"old"}},
		"between the renames":          {[]string{".unfinished/nightly/new/row", ".unfinished/nightly/old/old"}, []string{"old"}},
		"while the old one is removed": {[]string{".unfinished/nightly/old/half", "nightly/row"}, []string{"row"}},
		"during a deletion":            {[]string{".unfinished/nightly/deleted/half"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSnapshotFixture(t)
			f.write(t, f.path("other", "row"), "x")
			for _, file := range tc.there {
				f.write(t, f.path(file), "x")
			}
			require.NoError(t, as[driver.SnapshotCleaner](t, f.d).CleanUpSnapshots(context.Background()))
			assertFiles(t, f.path("nightly"), tc.want...)
			left := []string{"other"}
			if tc.want != nil {
				left = append(left, "nightly")
			}
			assertFiles(t, f.root, left...)
			assertFiles(t, f.path("other"), "row")
			assertFiles(t, string(f.handle), "row")
		})
	}
}

func TestCleanUpSnapshots_WithoutAny(t *testing.T) {
	d, _ := newManagedDriver(t)
	require.NoError(t, as[driver.SnapshotCleaner](t, d).CleanUpSnapshots(context.Background()))
}

// What is under the name is another snapshot: a failed one leaves nothing there.
func TestDeleteFailedSnapshot(t *testing.T) {
	f := newSnapshotFixture(t)
	remove := func(snap *types.Snapshot) string {
		t.Helper()
		other, err := as[driver.SnapshotCleaner](t, f.d).DeleteFailedSnapshot(context.Background(), snap)
		require.NoError(t, err)
		return other
	}
	for _, dir := range []string{"new", "deleted"} {
		f.write(t, f.path(".unfinished", "nightly", dir, "half"), "x")
	}
	require.Empty(t, remove(f.snap))
	assertFiles(t, f.root)
	require.Empty(t, remove(f.snap), "again")

	f.write(t, f.path("nightly", "row"), "x")
	f.write(t, f.path(".unfinished", "nightly", "new", "half"), "x")
	require.Equal(t, f.path("nightly"), remove(f.snap))
	assertFiles(t, f.root, "nightly")
	assertFiles(t, f.path("nightly"), "row")
	for _, name := range []string{"", ".", "..", ".unfinished", "../default"} {
		require.Empty(t, remove(&types.Snapshot{Name: name, Namespace: "default"}))
	}
	assertFiles(t, f.root, "nightly")
}

// If the snapshot can't be moved away, it stays as it was.
func TestDeleteSnapshot_CannotBeMoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can move everything")
	}
	f := newSnapshotFixture(t)
	dir, err := f.take()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(f.path(".unfinished"), 0o750))
	require.NoError(t, os.Chmod(dir, 0o550))
	require.NoError(t, os.Chmod(f.root, 0o500))
	err = f.d.DeleteSnapshot(context.Background(), driver.OpContext{Snapshot: f.snap}, driver.SnapshotHandle(dir))
	require.NoError(t, os.Chmod(f.root, 0o750))
	require.ErrorIs(t, err, os.ErrPermission)
	assertFiles(t, dir, "row")
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o550), info.Mode().Perm())
	require.NoError(t, os.Chmod(dir, 0o750))
}

// A deletion that fails can be repeated, and there is never half a snapshot
// under the name.
func TestDeleteSnapshot_FailsHalfway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	f := newSnapshotFixture(t)
	dir, err := f.take()
	require.NoError(t, err)
	stuck := func(d string) string { return filepath.Join(d, "stuck") }
	f.write(t, filepath.Join(stuck(dir), "file"), "x")
	require.NoError(t, os.Chmod(stuck(dir), 0o500))

	remove := func() error {
		return f.d.DeleteSnapshot(context.Background(), driver.OpContext{Snapshot: f.snap}, driver.SnapshotHandle(dir))
	}
	require.Error(t, remove())
	assert.NoDirExists(t, dir)
	require.Error(t, remove(), "still not gone")

	require.NoError(t, os.Chmod(stuck(f.path(".unfinished", "nightly", "deleted")), 0o700))
	require.NoError(t, remove())
	assertFiles(t, f.root)
}

// The handle is from before snapshotRoot was changed, and what is under the name
// now is something else.
func TestDeleteSnapshot_MissingElsewhere(t *testing.T) {
	f := newSnapshotFixture(t)
	dir, err := f.take()
	require.NoError(t, err)
	gone := driver.SnapshotHandle(filepath.Join(t.TempDir(), "default", "nightly"))
	require.NoError(t, f.d.DeleteSnapshot(context.Background(), driver.OpContext{Snapshot: f.snap}, gone))
	assertFiles(t, dir, "row")
}

func TestSnapshot_ReservedNames(t *testing.T) {
	f := newSnapshotFixture(t)
	f.write(t, f.path(".unfinished", "nightly", "new", "row"), "x")
	f.snap.Name = ".unfinished"
	_, err := f.take()
	require.ErrorIs(t, err, driver.ErrInvalidConfig)
	handle := driver.SnapshotHandle(f.path(".unfinished"))
	require.ErrorIs(t, f.d.DeleteSnapshot(context.Background(), driver.OpContext{Snapshot: f.snap}, handle), driver.ErrInvalidConfig)
	target := &types.Volume{Name: "restored", Namespace: "default"}
	_, err = f.d.RestoreFromSnapshot(context.Background(), driver.OpContext{Volume: target}, driver.RestoreRequest{Source: f.snap, SourceHandle: handle})
	require.ErrorIs(t, err, driver.ErrInvalidConfig)
	target.Name, target.AccessMode = ".unfinished", types.AccessModeRWO
	_, err = f.d.Provision(context.Background(), driver.OpContext{Volume: target}, driver.ProvisionRequest{})
	require.ErrorIs(t, err, driver.ErrInvalidConfig)
}

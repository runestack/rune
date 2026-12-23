package local_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
)

type restoreFixture struct {
	d      driver.Driver
	root   string
	req    driver.RestoreRequest
	target *types.Volume
}

// newRestoreFixture has a snapshot with one file, "row", that says "old".
func newRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	d, root := newManagedDriver(t)
	src := driver.OpContext{Volume: &types.Volume{Name: "src", Namespace: "default", AccessMode: types.AccessModeRWO}}
	handle, err := d.Provision(context.Background(), src, driver.ProvisionRequest{})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(string(handle), "row"), []byte("old"), 0o600))
	snap := &types.Snapshot{Name: "nightly", Namespace: "default", SourceVolume: "src"}
	source, err := d.Snapshot(context.Background(), src, driver.SnapshotRequest{Handle: handle, Snapshot: snap})
	require.NoError(t, err)
	return &restoreFixture{d: d, root: root,
		req:    driver.RestoreRequest{Source: snap, SourceHandle: source},
		target: &types.Volume{ID: "data-db-0", Name: "data-db-0", Namespace: "default", CreatedAt: time.Unix(1, 2)},
	}
}

func (f *restoreFixture) restore() (string, error) {
	h, err := f.d.RestoreFromSnapshot(context.Background(), driver.OpContext{Volume: f.target}, f.req)
	return string(h), err
}

func (f *restoreFixture) path(elem ...string) string {
	return filepath.Join(append([]string{f.root, "default"}, elem...)...)
}

func (f *restoreFixture) write(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}

func TestRestore_LeavesDataAlone(t *testing.T) {
	f := newRestoreFixture(t)
	f.write(t, f.path("data-db-0", "row"), "new")
	_, err := f.restore()
	require.ErrorIs(t, err, driver.ErrHasData)
	assert.ErrorContains(t, err, f.path("data-db-0"))
	assertContent(t, f.path("data-db-0", "row"), "new")
}

// A claim template's volume that is created again has the same name and ID.
func TestRestore_LeavesTheDataOfAnEarlierVolumeAlone(t *testing.T) {
	f := newRestoreFixture(t)
	dir, err := f.restore()
	require.NoError(t, err)
	f.write(t, filepath.Join(dir, "row"), "new")

	f.target.CreatedAt = f.target.CreatedAt.Add(time.Nanosecond)
	_, err = f.restore()
	require.ErrorIs(t, err, driver.ErrHasData)
	assertContent(t, filepath.Join(dir, "row"), "new")
}

// runed can stop after the copy is in place and before the volume says so.
func TestRestore_AgainForTheSameVolume(t *testing.T) {
	f := newRestoreFixture(t)
	dir, err := f.restore()
	require.NoError(t, err)
	f.write(t, filepath.Join(dir, "row"), "new")

	again, err := f.restore()
	require.NoError(t, err)
	assert.Equal(t, dir, again)
	assertContent(t, filepath.Join(dir, "row"), "new")

	other := *f.req.Source
	other.Name = "other"
	src := driver.OpContext{Volume: &types.Volume{Name: "src", Namespace: "default"}}
	f.req.Source = &other
	f.req.SourceHandle, err = f.d.Snapshot(context.Background(), src, driver.SnapshotRequest{Handle: driver.VolumeHandle(f.path("src")), Snapshot: &other})
	require.NoError(t, err)
	_, err = f.restore()
	require.ErrorIs(t, err, driver.ErrHasData, "another snapshot was asked for")
}

func TestRestore_AfterAnInterruptedCopy(t *testing.T) {
	f := newRestoreFixture(t)
	f.write(t, f.path(".restores", "data-db-0", "data", "half"), "x")
	require.NoError(t, os.MkdirAll(f.path("data-db-0"), 0o750))
	dir, err := f.restore()
	require.NoError(t, err)
	assertContent(t, filepath.Join(dir, "row"), "old")
	assert.NoFileExists(t, filepath.Join(dir, "half"))
	assert.NoDirExists(t, f.path(".restores", "data-db-0", "data"))
}

func TestRestore_FailedCopyLeavesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	f := newRestoreFixture(t)
	unreadable := filepath.Join(string(f.req.SourceHandle), "z")
	f.write(t, unreadable, "x")
	require.NoError(t, os.Chmod(unreadable, 0))
	_, err := f.restore()
	require.Error(t, err)
	assert.False(t, errors.Is(err, driver.ErrHasData))
	assert.NoDirExists(t, f.path("data-db-0"))
	assert.NoDirExists(t, f.path(".restores", "data-db-0"))

	require.NoError(t, os.Chmod(unreadable, 0o600))
	dir, err := f.restore()
	require.NoError(t, err)
	assertContent(t, filepath.Join(dir, "row"), "old")
}

// Something was written to the target after the copy and before the rename.
func TestRestore_DoesNotTakeOtherDataForItsOwn(t *testing.T) {
	f := newRestoreFixture(t)
	dir, err := f.restore()
	require.NoError(t, err)
	require.NoError(t, os.Rename(dir, f.path(".restores", "data-db-0", "data")))
	f.write(t, filepath.Join(dir, "foreign"), "x")
	for range 2 {
		_, err = f.restore()
		require.ErrorIs(t, err, driver.ErrHasData)
	}
	assertContent(t, filepath.Join(dir, "foreign"), "x")
}

func TestRestore_SnapshotTakenAgainUnderTheSameName(t *testing.T) {
	f := newRestoreFixture(t)
	_, err := f.restore()
	require.NoError(t, err)
	f.req.Source.CreatedAt = f.req.Source.CreatedAt.Add(time.Second)
	_, err = f.restore()
	require.ErrorIs(t, err, driver.ErrHasData)
}

func TestRestore_RefusesATargetThatItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	f := newRestoreFixture(t)
	f.write(t, f.path("data-db-0", "row"), "new")
	require.NoError(t, os.Chmod(f.path("data-db-0"), 0))
	_, err := f.restore()
	require.NoError(t, os.Chmod(f.path("data-db-0"), 0o750))
	require.ErrorIs(t, err, driver.ErrHasData)
	assertContent(t, f.path("data-db-0", "row"), "new")
}

func TestDelete_ForgetsTheRestore(t *testing.T) {
	f := newRestoreFixture(t)
	dir, err := f.restore()
	require.NoError(t, err)
	require.DirExists(t, f.path(".restores", "data-db-0"))
	require.NoError(t, f.d.Delete(context.Background(), driver.OpContext{Volume: f.target}, driver.VolumeHandle(dir)))
	assert.NoDirExists(t, dir)
	assert.NoDirExists(t, f.path(".restores", "data-db-0"))
}

func TestProvision_RefusesTheRestoresDirectory(t *testing.T) {
	d, _ := newManagedDriver(t)
	_, err := d.Provision(context.Background(), driver.OpContext{Volume: &types.Volume{Name: ".restores", Namespace: "default", AccessMode: types.AccessModeRWO}}, driver.ProvisionRequest{})
	require.ErrorIs(t, err, driver.ErrInvalidConfig)
}

package local

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiskFull(t *testing.T) {
	full := &fs.PathError{Op: "write", Path: "/x", Err: syscall.ENOSPC}
	assert.ErrorContains(t, diskFull(errors.Join(full, nil)), "the disk is full, so the copy was removed again")
	other := errors.New("other")
	assert.Equal(t, other, diskFull(other))
}

func TestSnapshotPath_LeavesOutUnfinishedWork(t *testing.T) {
	d := &managedDriver{cfg: &Config{SnapshotRoot: t.TempDir()}}
	dir := filepath.Join(d.cfg.SnapshotRoot, "ns", unfinishedDir)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	_, err := d.snapshotPath(dir)
	require.ErrorContains(t, err, "is not a snapshot directory")
}

func TestRestoreTree_NoticesThatTheSnapshotIsGone(t *testing.T) {
	root := t.TempDir()
	snapshot, volume := filepath.Join(root, "snapshots", "nightly"), filepath.Join(root, "volumes", "data")
	require.NoError(t, os.MkdirAll(snapshot, 0o750))
	for i := range 3000 { // enough to still be copying below
		require.NoError(t, os.WriteFile(filepath.Join(snapshot, strconv.Itoa(i)), nil, 0o600))
	}
	done := make(chan error, 1)
	go func() { done <- restoreTree(context.Background(), snapshot, volume, "", nil) }()
	require.Eventually(t, func() bool {
		_, err := os.Lstat(filepath.Join(root, "volumes", restoresDir, "data", "data", "0"))
		return err == nil
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, deleteSnapshotTree(snapshot))
	require.ErrorContains(t, <-done, "deleted during the restore")
	assert.NoDirExists(t, volume)
}

func TestIfKept(t *testing.T) {
	take := func(volume, snapshot string) error {
		_, err := snapshotTree(context.Background(), volume, snapshot, nil, flush)
		return err
	}
	failed := errors.New("copy failed")
	for name, tc := range map[string]struct {
		meanwhile func(snapshot, volume string) error
		want      string
	}{
		"kept":        {func(string, string) error { return nil }, ""},
		"copy failed": {func(string, string) error { return failed }, failed.Error()},
		"deleted":     {func(snapshot, _ string) error { return deleteSnapshotTree(snapshot) }, "deleted during the restore"},
		"replaced":    {func(snapshot, volume string) error { return take(volume, snapshot) }, "deleted during the restore"},
		"taken again": {func(snapshot, volume string) error {
			return errors.Join(deleteSnapshotTree(snapshot), take(volume, snapshot))
		}, "deleted during the restore"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			snapshot, volume := filepath.Join(root, "ns", "nightly"), filepath.Join(root, "volume")
			require.NoError(t, os.MkdirAll(volume, 0o750))
			require.NoError(t, take(volume, snapshot))
			err := ifKept(snapshot, func() error { return tc.meanwhile(snapshot, volume) })
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

// The last step is to write the renames to disk.
func TestSnapshotTree_LastFlushFails(t *testing.T) {
	for name, old := range map[string]bool{"nothing there before": false, "older snapshot": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			snapshot, volume := filepath.Join(root, "ns", "nightly"), filepath.Join(root, "volume")
			require.NoError(t, os.MkdirAll(volume, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(volume, "new"), nil, 0o600))
			if old {
				require.NoError(t, os.MkdirAll(snapshot, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(snapshot, "old"), nil, 0o600))
			}
			failed := errors.New("no")
			_, err := snapshotTree(context.Background(), volume, snapshot, nil, func(dir string) error {
				if dir == filepath.Dir(snapshot) {
					return failed
				}
				return nil
			})
			require.ErrorIs(t, err, failed)
			assert.NoDirExists(t, filepath.Join(root, "ns", unfinishedDir))
			assert.NoFileExists(t, filepath.Join(snapshot, "new"))
			if old {
				assert.FileExists(t, filepath.Join(snapshot, "old"))
			} else {
				assert.NoDirExists(t, snapshot)
			}
		})
	}
}

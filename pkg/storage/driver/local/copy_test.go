package local

import (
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
	go func() { done <- restoreTree(snapshot, volume, "") }()
	require.Eventually(t, func() bool {
		_, err := os.Lstat(filepath.Join(root, "volumes", restoresDir, "data", "data", "0"))
		return err == nil
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, deleteSnapshotTree(snapshot))
	require.ErrorContains(t, <-done, "deleted during the restore")
	assert.NoDirExists(t, volume)
}

func TestIfKept(t *testing.T) {
	failed := errors.New("copy failed")
	for name, tc := range map[string]struct {
		meanwhile func(snapshot, volume string) error
		want      string
	}{
		"kept":        {func(string, string) error { return nil }, ""},
		"copy failed": {func(string, string) error { return failed }, failed.Error()},
		"deleted":     {func(snapshot, _ string) error { return deleteSnapshotTree(snapshot) }, "deleted during the restore"},
		"replaced":    {func(snapshot, volume string) error { return snapshotTree(volume, snapshot) }, "deleted during the restore"},
		"taken again": {func(snapshot, volume string) error {
			return errors.Join(deleteSnapshotTree(snapshot), snapshotTree(volume, snapshot))
		}, "deleted during the restore"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			snapshot, volume := filepath.Join(root, "ns", "nightly"), filepath.Join(root, "volume")
			require.NoError(t, os.MkdirAll(volume, 0o750))
			require.NoError(t, snapshotTree(volume, snapshot))
			err := ifKept(snapshot, func() error { return tc.meanwhile(snapshot, volume) })
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

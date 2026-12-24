package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// foreignVolume provisions a volume with a file, for which runed has another uid
// than the files' owner.
func foreignVolume(t *testing.T) (d driver.Driver, opctx driver.OpContext, handle driver.VolumeHandle) {
	t.Helper()
	t.Cleanup(func() { runedUID = os.Geteuid })
	runedUID = func() int { return 4242 }
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	d, err = factoryManaged(map[string]any{"localVolumeRoot": root})
	require.NoError(t, err)
	opctx = driver.OpContext{Volume: &types.Volume{Name: "pg", Namespace: "shop", AccessMode: types.AccessModeRWO}}
	handle, err = d.Provision(context.Background(), opctx, driver.ProvisionRequest{})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(string(handle), "base"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(string(handle), "base", "1"), []byte("x"), 0o600))
	return d, opctx, handle
}

func lock(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // a directory
}

func TestForeignFiles_CannotBeRead(t *testing.T) {
	d, opctx, handle := foreignVolume(t)
	lock(t, filepath.Join(string(handle), "base"))
	ctx := context.Background()
	noted := false
	snapshot := driver.SnapshotRequest{Handle: handle, Snapshot: &types.Snapshot{Name: "nightly", Namespace: "shop"},
		Note: func(string, string) { noted = true }}
	owner := os.Geteuid()

	_, err := d.Snapshot(ctx, opctx, snapshot)
	require.ErrorIs(t, err, os.ErrPermission)
	require.False(t, noted)
	for _, want := range []string{"volume shop/pg", "another user", "pg_dump", snapshotDocs} {
		require.ErrorContains(t, err, want)
	}
	reporter, ok := driver.As[driver.UsageReporter](d)
	require.True(t, ok)
	used, _, err := reporter.Usage(ctx, opctx, handle)
	require.ErrorContains(t, err, "volume shop/pg")
	require.ErrorContains(t, err, "another user")
	require.Zero(t, used)
	err = d.Delete(ctx, opctx, handle)
	for _, want := range []string{"volume shop/pg are still in " + string(handle), "another user", "If `rune get volume pg -n shop` finds a volume, leave the directory alone", "a new volume with this name"} {
		require.ErrorContains(t, err, want)
	}

	// The same without another user: nothing about one, only the error.
	runedUID = func() int { return owner }
	_, err = d.Snapshot(ctx, opctx, snapshot)
	require.ErrorIs(t, err, os.ErrPermission)
	require.NotContains(t, err.Error(), "another user")
	err = d.Delete(ctx, opctx, handle)
	require.ErrorContains(t, err, "are still in "+string(handle))
	require.NotContains(t, err.Error(), "another user")
}

func TestForeignFiles_OwnersAreNotKept(t *testing.T) {
	d, opctx, handle := foreignVolume(t)
	var reason, message string
	take := func() {
		reason, message = "", ""
		_, err := d.Snapshot(context.Background(), opctx, driver.SnapshotRequest{Handle: handle,
			Snapshot: &types.Snapshot{Name: "nightly", Namespace: "shop"}, Note: func(r, m string) { reason, message = r, m }})
		require.NoError(t, err)
	}
	take()
	require.Equal(t, types.SnapshotReasonOwnersNotKept, reason)
	for _, want := range []string{"doesn't keep file owners", "belong to runed's user (uid 4242) after a restore", "chown", snapshotDocs} {
		require.Contains(t, message, want)
	}
	_, err := d.Snapshot(context.Background(), opctx, driver.SnapshotRequest{Handle: handle, Snapshot: &types.Snapshot{Name: "unasked", Namespace: "shop"}})
	require.NoError(t, err, "nobody asked for notes")
	runedUID = os.Geteuid
	take()
	require.Empty(t, reason+message)
}

func TestForeignOwner_OnlyIfThatIsWhy(t *testing.T) {
	_, _, handle := foreignVolume(t)
	for _, why := range []error{syscall.EACCES, syscall.EPERM, syscall.ENOSPC, syscall.EIO} {
		_, ok := foreignOwner(string(handle), &os.PathError{Op: "open", Path: string(handle), Err: why})
		require.Equal(t, errors.Is(why, os.ErrPermission), ok, why)
	}
	_, ok := foreignOwner(string(handle), &os.PathError{Op: "open", Path: string(handle) + "/gone", Err: syscall.EACCES})
	require.False(t, ok)
}

func TestOwners_NotKept(t *testing.T) {
	t.Cleanup(func() { runedUID = os.Geteuid })
	runedUID = func() int { return 998 }
	require.Empty(t, owners{}.notKept())
	require.Empty(t, owners{998: true}.notKept())
	require.Contains(t, owners{1000: true, 998: true, 70: true}.notKept(), "files of uid 70, uid 1000 belong")
	require.Contains(t, owners{1: true, 2: true, 3: true}.notKept(), "files of uid 1, uid 2, uid 3 belong")
	require.Contains(t, owners{1: true, 2: true, 3: true, 4: true}.notKept(), "files of uid 1, uid 2, uid 3, others belong")
}

// ext4 has a lost+found at the top, which only root may read.
func TestUsage_SkipsLostAndFound(t *testing.T) {
	_, _, handle := foreignVolume(t)
	dir := filepath.Join(string(handle), "lost+found")
	require.NoError(t, os.Mkdir(dir, 0o700))
	lock(t, dir)
	used, err := duDir(context.Background(), string(handle))
	require.NoError(t, err)
	require.Equal(t, uint64(1), used)
}

func TestOwners_OfASingleFile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can change the owner")
	}
	src := t.TempDir()
	file := filepath.Join(src, "sub", "file")
	mustWrite(t, file, 1)
	require.NoError(t, os.Chown(file, 70, 70))
	did, err := copyTree(context.Background(), src, filepath.Join(t.TempDir(), "copy"), nil)
	require.NoError(t, err)
	require.Equal(t, owners{0: true, 70: true}, did.owners)
}

func TestOwners_OfAnEmptyVolume(t *testing.T) {
	did, err := copyTree(context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "copy"), nil)
	require.NoError(t, err)
	require.Equal(t, owners{os.Geteuid(): true}, did.owners)
}

func TestForeignOwner_StaysInTheVolume(t *testing.T) {
	_, _, handle := foreignVolume(t)
	dir, outside := string(handle), t.TempDir()
	mustWrite(t, filepath.Join(outside, "file"), 1)
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "link")))
	mustWrite(t, filepath.Join(dir, "..", "other"), 1)
	for path, want := range map[string]bool{"base/1": true, "link": true, ".": true, "link/file": false, "../other": false} {
		for _, p := range []string{path, filepath.Join(dir, path)} {
			_, ok := foreignOwner(dir, &os.PathError{Op: "open", Path: p, Err: syscall.EACCES})
			require.Equal(t, want, ok, p)
		}
	}

	lock(t, dir)
	_, ok := foreignOwner(dir, &os.PathError{Op: "open", Path: dir, Err: syscall.EACCES})
	require.True(t, ok, "runed can't even open the volume")
}

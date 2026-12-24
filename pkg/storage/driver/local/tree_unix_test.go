//go:build !windows

package local

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func write(t *testing.T, content string, elem ...string) {
	t.Helper()
	file := filepath.Join(elem...)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
}

// inTime fails the test if f hangs.
func inTime(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("it hangs")
	}
}

func files(t *testing.T, dir string) (names []string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dir, p); rel != "." {
			names = append(names, rel)
		}
		return err
	}))
	return names
}

// special makes one of everything that has no data, and returns how many.
func special(t *testing.T, dir string) int {
	t.Helper()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600))
	// A socket's path can't be as long as those of t.TempDir on macOS.
	short, err := os.MkdirTemp("/tmp", "rune")
	require.NoError(t, err)
	defer os.RemoveAll(short)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(short, "s"), Net: "unix"})
	require.NoError(t, err)
	l.SetUnlinkOnClose(false)
	defer l.Close()
	n := 1
	if os.Rename(filepath.Join(short, "s"), filepath.Join(dir, "socket")) == nil {
		n++
	}
	if os.Geteuid() == 0 {
		const null, noSuchLoop = 0x103, 0x7ff
		require.NoError(t, syscall.Mknod(filepath.Join(dir, "null"), syscall.S_IFCHR|0o600, null))
		require.NoError(t, syscall.Mknod(filepath.Join(dir, "loop"), syscall.S_IFBLK|0o600, noSuchLoop))
		n += 2
	}
	return n
}

func TestCopyTree(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	write(t, "data", src, "sub", "file")
	require.NoError(t, os.Chmod(filepath.Join(src, "sub", "file"), 0o640))
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(src, "link")))
	want := special(t, filepath.Join(src, "sub"))
	inTime(t, func() {
		did, err := copyTree(context.Background(), src, dst, nil)
		assert.NoError(t, err)
		assert.Equal(t, want, did.leftOut)
	})
	assert.Equal(t, []string{"link", "sub", "sub/file"}, files(t, dst))
	link, err := os.Readlink(filepath.Join(dst, "link"))
	require.NoError(t, err)
	assert.Equal(t, "/etc/passwd", link)
	content, err := os.ReadFile(filepath.Join(dst, "sub", "file"))
	require.NoError(t, err)
	assert.Equal(t, "data", string(content))
	info, err := os.Stat(filepath.Join(dst, "sub", "file"))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o640), info.Mode())
}

// What was a file or directory when it was listed is something else when it is opened.
func TestVolumeTree_ChangedMeanwhile(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	write(t, "outside", outside, "file")
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "sub")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "file"), filepath.Join(dir, "file")))
	special(t, dir)
	tree, err := openTree(dir)
	require.NoError(t, err)
	defer tree.Close()

	for _, name := range []string{"file", "sub/file"} {
		_, err := tree.openIfRegular(name)
		if !errors.Is(err, errNotRegular) { // on Linux, the link itself is looked at
			assert.ErrorContains(t, err, "escapes", name)
		}
	}
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(dir, "empty")))
	for _, name := range []string{"sub", "empty"} {
		_, err = tree.ReadDir(name)
		assert.ErrorContains(t, err, "escapes", name)
	}
	inTime(t, func() {
		_, err := tree.openIfRegular("pipe")
		assert.ErrorIs(t, err, errNotRegular)
		_, err = tree.ReadDir("pipe")
		assert.Error(t, err)
		if os.Geteuid() == 0 {
			_, err = tree.openIfRegular("null")
			assert.ErrorIs(t, err, errNotRegular)
		}
	})
	_, err = tree.ReadDir(strings.Repeat("a/", 2048) + "a")
	assert.ErrorIs(t, err, syscall.ENAMETOOLONG)
}

// What a name stands for can change while it's copied.
func TestVolume_DirectoryTurnsIntoALink(t *testing.T) {
	root := t.TempDir()
	volume, outside := filepath.Join(root, "volume"), filepath.Join(root, "outside")
	for _, name := range strings.Split("abcdefghijklmnopqrstuvwxyz", "") {
		write(t, "own", volume, "sub", name)
		write(t, "outside, and longer", outside, name)
	}
	require.NoError(t, os.Symlink(outside, filepath.Join(volume, "link")))
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		at := func(name string) string { return filepath.Join(volume, name) }
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(at("sub"), at("own"))
			_ = os.Rename(at("link"), at("sub"))
			_ = os.Rename(at("sub"), at("link"))
			_ = os.Rename(at("own"), at("sub"))
		}
	}()
	defer func() { close(stop); <-stopped }()

	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
		snapshot := filepath.Join(root, "ns", "nightly")
		_, _ = snapshotTree(context.Background(), volume, snapshot, nil, flush) // can fail, as the volume changes
		_ = filepath.WalkDir(snapshot, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				content, _ := os.ReadFile(p)
				require.Equal(t, "own", string(content))
			}
			return nil
		})
		used, _ := duDir(context.Background(), volume)
		require.LessOrEqual(t, used, uint64(2*26*len("own")))
	}
}

// Files come, go and turn into pipes while they are copied. None of that is an error.
func TestCopyTree_WhileFilesChange(t *testing.T) {
	src, spare := t.TempDir(), t.TempDir()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		next := filepath.Join(spare, "next")
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(next, nil, 0o600)
			_ = os.Rename(next, filepath.Join(src, "turns"))
			_ = syscall.Mkfifo(next, 0o600)
			_ = os.Rename(next, filepath.Join(src, "turns"))
			_ = os.WriteFile(filepath.Join(src, "file"), nil, 0o600)
			_ = os.Mkdir(filepath.Join(src, "dir"), 0o700)
			_ = os.Remove(filepath.Join(src, "file"))
			_ = os.Remove(filepath.Join(src, "dir"))
		}
	}()
	defer func() { close(stop); <-stopped }()
	for i, until := 0, time.Now().Add(2*time.Second); time.Now().Before(until); i++ {
		_, err := copyTree(context.Background(), src, filepath.Join(spare, strconv.Itoa(i)), nil)
		require.NoError(t, err)
	}
}

// The entries are from before something else took their place.
func TestCopyTree_LeavesOutWhatTurnedIntoSomethingElse(t *testing.T) {
	src := t.TempDir()
	write(t, "x", src, "sub", "file")
	write(t, "x", src, "z")
	require.NoError(t, os.Symlink("z", filepath.Join(src, "link")))
	require.NoError(t, os.Symlink("z", filepath.Join(src, "sub", "link")))
	turnIntoFile := func(name string) {
		require.NoError(t, os.RemoveAll(filepath.Join(src, name)))
		write(t, "x", src, name)
	}

	turned := false
	did, err := copyTree(context.Background(), src, filepath.Join(t.TempDir(), "copy"), func(dst string, _ int64) error {
		// After "sub" is made in the copy, and before it's read. The check for "link" comes first.
		if _, err := os.Lstat(filepath.Join(dst, "link")); err == nil && !turned {
			turned = true
			turnIntoFile("sub")
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, turned)
	require.Equal(t, 1, did.changed)
	require.Zero(t, did.leftOut)

	tree, err := openTree(src)
	require.NoError(t, err)
	defer tree.Close()
	c := &treeCopy{ctx: context.Background(), from: tree}
	turnIntoFile("link")
	for i, e := range []struct {
		name string
		mode fs.FileMode
	}{{"link", fs.ModeSymlink}, {"sub/link", fs.ModeSymlink}, {"sub/file", 0}} {
		require.NoError(t, c.entry(e.name, staleEntry{e.mode}), e.name)
		require.Equal(t, i+1, c.changed, e.name)
	}
}

type staleEntry struct{ mode fs.FileMode }

func (e staleEntry) Name() string               { return "" }
func (e staleEntry) IsDir() bool                { return e.mode.IsDir() }
func (e staleEntry) Type() fs.FileMode          { return e.mode }
func (e staleEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func TestDelete_StaysInTheTree(t *testing.T) {
	root := t.TempDir()
	snapshot, outside := filepath.Join(root, "ns", "nightly"), filepath.Join(root, "outside")
	write(t, "x", outside, "file")
	write(t, "x", snapshot, "sub", "file")
	require.NoError(t, os.Symlink(outside, filepath.Join(snapshot, "link")))
	special(t, snapshot)
	inTime(t, func() { assert.NoError(t, deleteSnapshotTree(snapshot)) })
	assert.Empty(t, files(t, filepath.Dir(snapshot)))
	assert.FileExists(t, filepath.Join(outside, "file"))
}

func TestUsage_CountsOnlyFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, "12345", dir, "sub", "file")
	special(t, dir)
	inTime(t, func() {
		used, err := duDir(context.Background(), dir)
		assert.NoError(t, err)
		assert.Equal(t, uint64(5), used)
	})
}

func TestSnapshot_SaysWhatItLeftOut(t *testing.T) {
	root := t.TempDir()
	d, err := factoryManaged(map[string]any{"localVolumeRoot": root})
	require.NoError(t, err)
	volume := &types.Volume{Name: "data", Namespace: "default", AccessMode: types.AccessModeRWO}
	opctx := driver.OpContext{Volume: volume}
	handle, err := d.Provision(context.Background(), opctx, driver.ProvisionRequest{})
	require.NoError(t, err)
	calls := []int{}
	take := func() {
		inTime(t, func() {
			_, err := d.Snapshot(context.Background(), opctx, driver.SnapshotRequest{Handle: handle,
				Snapshot: &types.Snapshot{Name: "nightly", Namespace: "default"}, LeftOut: func(n int) { calls = append(calls, n) }})
			assert.NoError(t, err)
		})
	}
	take()
	assert.Empty(t, calls)
	want := special(t, string(handle))
	take()
	assert.Equal(t, []int{want}, calls)
}

func TestSnapshot_SaysWhatChanged(t *testing.T) {
	d, opctx, handle := foreignVolume(t)
	foreign := runedUID
	want := special(t, string(handle))
	const twoChanged = "2 of the volume's files, directories or links became something else"
	take := func(change bool) (reason, message string, leftOut int) {
		leftOut = -1
		for _, name := range []string{"z1", "z2"} {
			require.NoError(t, os.RemoveAll(filepath.Join(string(handle), name)))
			write(t, "x", string(handle), name, "file")
		}
		req := driver.SnapshotRequest{Handle: handle, Snapshot: &types.Snapshot{Name: "nightly", Namespace: "shop"},
			Note: func(r, m string) { reason, message = r, m }, LeftOut: func(n int) { leftOut = n },
			CheckDisk: func(string, int64) error {
				if change { // once the names are listed
					change = false
					for _, name := range []string{"z1", "z2"} {
						require.NoError(t, os.RemoveAll(filepath.Join(string(handle), name)))
						write(t, "x", string(handle), name)
					}
				}
				return nil
			}}
		_, err := d.Snapshot(context.Background(), opctx, req)
		require.NoError(t, err)
		return reason, message, leftOut
	}

	reason, message, leftOut := take(true)
	require.Equal(t, types.SnapshotReasonOwnersNotKept, reason)
	require.Contains(t, message, twoChanged)
	require.Contains(t, message, "Take it again while the service is stopped. Also, the snapshot doesn't keep file owners")
	require.Equal(t, want, leftOut)

	runedUID = os.Geteuid
	reason, message, _ = take(true)
	require.Equal(t, types.SnapshotReasonFilesLeftOut, reason)
	require.Contains(t, message, twoChanged)
	require.NotContains(t, message, "owners")

	reason, message, leftOut = take(false)
	require.Empty(t, reason+message, "pipes, sockets and devices are only for the log")
	require.Equal(t, want, leftOut)

	runedUID = foreign
	reason, message, _ = take(false)
	require.Equal(t, types.SnapshotReasonOwnersNotKept, reason)
	require.NotContains(t, message, "became something else")

	for _, name := range []string{"pipe", "socket", "null", "loop"} {
		require.NoError(t, os.RemoveAll(filepath.Join(string(handle), name)))
	}
	_, message, leftOut = take(true)
	require.Contains(t, message, twoChanged)
	require.Equal(t, -1, leftOut, "nothing for the log")
}

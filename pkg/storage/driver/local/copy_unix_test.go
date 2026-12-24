//go:build !windows

package local

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mb = 1 << 20

func appendTo(t *testing.T, file string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Write(data)
	require.NoError(t, errors.Join(err, f.Close()))
}

func read(t *testing.T, elem ...string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(elem...))
	require.NoError(t, err)
	return string(content)
}

// The copy is bounded by the size that the file had at first.
func TestCopyTree_FileThatGrows(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	write(t, string(bytes.Repeat([]byte("a"), 20*mb)), src, "file")
	more, checks := bytes.Repeat([]byte("b"), 32*mb), 0
	_, err := copyTree(context.Background(), src, dst, func(_ string, n int64) error {
		if n > 0 {
			appendTo(t, filepath.Join(src, "file"), more)
			checks++
		}
		if checks > 5 {
			return errors.New("it goes on and on")
		}
		return nil
	})
	require.NoError(t, err)
	got := read(t, dst, "file")
	require.Len(t, got, 20*mb)
	require.NotContains(t, got, "b")
}

func TestCopyTree_FileThatShrinks(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	write(t, string(bytes.Repeat([]byte("a"), 40*mb)), src, "file")
	checks := 0
	_, err := copyTree(context.Background(), src, dst, func(_ string, n int64) error {
		if n > 0 {
			if checks++; checks == 2 {
				return os.Truncate(filepath.Join(src, "file"), 10)
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "aaaaaaaaaa", read(t, dst, "file"))
}

func TestCopyTree_Links(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	write(t, "same", src, "a")
	write(t, "same", src, "other")
	write(t, "old", src, "x1")
	require.NoError(t, os.Mkdir(filepath.Join(src, "sub"), 0o700))
	require.NoError(t, os.Link(filepath.Join(src, "a"), filepath.Join(src, "b")))
	require.NoError(t, os.Link(filepath.Join(src, "a"), filepath.Join(src, "sub", "c")))
	require.NoError(t, os.Link(filepath.Join(src, "x1"), filepath.Join(src, "x2")))
	_, err := copyTree(context.Background(), src, dst, func(string, int64) error {
		if info, err := os.Stat(filepath.Join(dst, "x1")); err == nil && info.Size() > 0 {
			return os.WriteFile(filepath.Join(src, "x1"), []byte("new, and longer"), 0o600)
		}
		return nil
	})
	require.NoError(t, err)
	stat := func(name string) os.FileInfo {
		info, err := os.Stat(filepath.Join(dst, name))
		require.NoError(t, err)
		return info
	}
	for _, name := range []string{"b", "sub/c", "other"} {
		assert.Equal(t, "same", read(t, dst, name), name)
		assert.Equal(t, name != "other", os.SameFile(stat("a"), stat(name)), name)
	}
	assert.Equal(t, "old", read(t, dst, "x1"))
	assert.Equal(t, "new, and longer", read(t, dst, "x2"), "it changed after x1 was copied")
}

func TestCopyTree_Holes(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "copy")
	for name, at := range map[string][]int64{"empty": nil, "start": {0}, "middle": {0, 100 * mb, 100*mb + 5000}, "end": {200*mb - 4}} {
		f, err := os.Create(filepath.Join(src, name))
		require.NoError(t, err)
		require.NoError(t, f.Truncate(200*mb))
		for _, off := range at {
			_, err := f.WriteAt([]byte("data"), off)
			require.NoError(t, err)
		}
		require.NoError(t, f.Close())
	}
	asked := int64(0)
	_, err := copyTree(context.Background(), src, dst, func(_ string, n int64) error { asked += n; return nil })
	require.NoError(t, err)
	require.Less(t, asked, int64(40*mb))
	for _, name := range []string{"empty", "start", "middle", "end"} {
		require.True(t, read(t, src, name) == read(t, dst, name), name)
		var st syscall.Stat_t
		require.NoError(t, syscall.Stat(filepath.Join(dst, name), &st))
		require.Less(t, st.Blocks*512, int64(40*mb), name)
	}
}

func TestCopy_StopsBeforeTheDiskIsFull(t *testing.T) {
	root := t.TempDir()
	volume := filepath.Join(root, "volume")
	write(t, string(make([]byte, 100)), volume, "a")
	write(t, string(make([]byte, 100)), volume, "b")
	full := errors.New("no room")
	room := func(dir string, n int64) error {
		require.DirExists(t, dir)
		if used, err := duDir(context.Background(), dir); err != nil || int64(used)+n > 150 { //nolint:gosec // small
			return errors.Join(full, err)
		}
		return nil
	}
	ctx := context.Background()
	_, err := snapshotTree(ctx, volume, filepath.Join(root, "ns", "nightly"), room, flush)
	require.ErrorIs(t, err, full)
	require.ErrorContains(t, err, "the copy was stopped and removed again")
	require.Empty(t, files(t, filepath.Join(root, "ns")))

	require.ErrorIs(t, restoreTree(ctx, volume, filepath.Join(root, "restored", "data"), "", room), full)
	for _, name := range files(t, filepath.Join(root, "restored")) {
		require.NotContains(t, name, "/a")
	}
}

func TestCopy_StopsWithRuned(t *testing.T) {
	root := t.TempDir()
	volume := filepath.Join(root, "volume")
	write(t, string(make([]byte, 60*mb)), volume, "file")
	ctx, cancel := context.WithCancel(context.Background())
	checks := 0
	_, err := snapshotTree(ctx, volume, filepath.Join(root, "ns", "nightly"), func(_ string, n int64) error {
		if n > 0 {
			checks++
			cancel()
		}
		return nil
	}, flush)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, checks, "in the middle of the file")
	require.Empty(t, files(t, filepath.Join(root, "ns")))

	require.ErrorIs(t, restoreTree(ctx, volume, filepath.Join(root, "restored"), "", nil), context.Canceled)
}

func TestCopy_StopsWithTheCallersContext(t *testing.T) {
	d, err := factoryManaged(map[string]any{"localVolumeRoot": t.TempDir()})
	require.NoError(t, err)
	opctx := func(name string) driver.OpContext {
		return driver.OpContext{Volume: &types.Volume{Name: name, Namespace: "default", AccessMode: types.AccessModeRWO}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	handle, err := d.Provision(ctx, opctx("data"), driver.ProvisionRequest{})
	require.NoError(t, err)
	write(t, "x", string(handle), "file")
	req := driver.SnapshotRequest{Handle: handle, Snapshot: &types.Snapshot{Name: "nightly", Namespace: "default"}}
	snapshot, err := d.Snapshot(ctx, opctx("data"), req)
	require.NoError(t, err)

	cancel()
	_, err = d.Snapshot(ctx, opctx("data"), req)
	require.ErrorIs(t, err, context.Canceled)
	_, err = d.RestoreFromSnapshot(ctx, opctx("restored"), driver.RestoreRequest{Source: req.Snapshot, SourceHandle: snapshot})
	require.ErrorIs(t, err, context.Canceled)
}

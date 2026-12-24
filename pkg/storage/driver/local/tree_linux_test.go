package local

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// opened returns a function that says whether file was opened since the last call.
func opened(t *testing.T, file string) func() bool {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	_, err = unix.InotifyAddWatch(fd, file, unix.IN_OPEN)
	require.NoError(t, err)
	return func() bool {
		n, _ := unix.Read(fd, make([]byte, 4096))
		return n > 0
	}
}

// Opening a device can already have an effect. A pipe stands in for it here, as
// only root can make a device.
func TestVolumeTree_OpensOnlyRegularFiles(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	require.NoError(t, unix.Mkfifo(pipe, 0o600))
	wasOpened := opened(t, pipe)
	f, err := os.OpenFile(pipe, os.O_RDONLY|unix.O_NONBLOCK, 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.True(t, wasOpened(), "the test notices it")

	tree, err := openTree(dir)
	require.NoError(t, err)
	defer tree.Close()
	_, err = tree.openIfRegular("pipe")
	require.ErrorIs(t, err, errNotRegular)
	_, err = tree.ReadDir("pipe")
	require.ErrorIs(t, err, unix.ENOTDIR)
	require.False(t, wasOpened())
}

// Only regular files are opened, also if a name changes what it stands for.
func TestCopyTree_OpensOnlyRegularFiles(t *testing.T) {
	src, spare := t.TempDir(), t.TempDir()
	file, pipe := filepath.Join(src, "file"), filepath.Join(spare, "pipe")
	write(t, "data", file)
	require.NoError(t, unix.Mkfifo(pipe, 0o600))
	wasOpened := opened(t, pipe)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_ = unix.Renameat2(unix.AT_FDCWD, file, unix.AT_FDCWD, pipe, unix.RENAME_EXCHANGE)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	copied, changed := 0, 0
	for i, until := 0, time.Now().Add(2*time.Second); time.Now().Before(until); i++ {
		out, err := copyTree(context.Background(), src, filepath.Join(spare, strconv.Itoa(i)), nil)
		require.NoError(t, err)
		changed += out.changed
		copied += 1 - out.changed
	}
	require.NotZero(t, copied)
	require.NotZero(t, changed)
	require.False(t, wasOpened())
}

// Without /proc no file can be opened. That isn't an empty volume.
func TestCopyTree_FailsWithoutProc(t *testing.T) {
	src := t.TempDir()
	write(t, "data", src, "file")
	defer func(was string) { openFiles = was }(openFiles)
	openFiles = filepath.Join(t.TempDir(), "gone")
	_, err := copyTree(context.Background(), src, filepath.Join(t.TempDir(), "copy"), nil)
	require.ErrorContains(t, err, "open file: ")
	require.ErrorContains(t, err, "is /proc mounted?")
}

//go:build linux

package blockfs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Runs the real blkid and mkfs against loop devices, pinning the exit
// codes and output this package depends on.
func TestLinux_EnsureFormatted(t *testing.T) {
	requireLoop(t)
	ctx := context.Background()

	t.Run("populated disk is left alone", func(t *testing.T) {
		dev, img := loopImage(t)
		run(t, "mkfs.ext4", "-q", "-F", dev)
		mnt := t.TempDir()
		run(t, "mount", dev, mnt)
		require.NoError(t, os.WriteFile(filepath.Join(mnt, "data"), []byte("keep"), 0o644))
		run(t, "umount", mnt)

		require.NoError(t, EnsureFormatted(ctx, "test", dev, "ext4"))

		run(t, "mount", dev, mnt)
		defer func() { _ = exec.Command("umount", mnt).Run() }()
		b, err := os.ReadFile(filepath.Join(mnt, "data"))
		require.NoError(t, err, "the existing filesystem must survive (image %s)", img)
		assert.Equal(t, "keep", string(b))
	})

	t.Run("blank disk is formatted", func(t *testing.T) {
		dev, _ := loopImage(t)
		require.NoError(t, EnsureFormatted(ctx, "test", dev, "ext4"))
		assert.Equal(t, "ext4", run(t, "blkid", "-p", "-o", "value", "-s", "TYPE", dev))
	})

	t.Run("partitioned disk is refused", func(t *testing.T) {
		dev, _ := loopImage(t)
		cmd := exec.Command("sfdisk", "-q", dev)
		cmd.Stdin = strings.NewReader("label: gpt\n")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		err = EnsureFormatted(ctx, "test", dev, "ext4")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "partition table")
	})

	// blkid exits 2 without a word for both of these.
	t.Run("damaged ext4 superblock is refused", func(t *testing.T) {
		dev, _ := loopImage(t)
		run(t, "mkfs.ext4", "-q", "-F", dev)
		// Flip a byte inside the primary superblock (at 1024) so its
		// metadata checksum no longer matches.
		f, err := os.OpenFile(dev, os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteAt([]byte{0xff, 0xff, 0xff, 0xff}, 1024+0x20)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		// Whether or not this blkid still names it ext4, it must not be
		// reformatted: the damaged bytes are still there afterwards.
		_ = EnsureFormatted(ctx, "test", dev, "ext4")
		got := make([]byte, 4)
		g, err := os.Open(dev)
		require.NoError(t, err)
		_, err = g.ReadAt(got, 1024+0x20)
		require.NoError(t, err)
		require.NoError(t, g.Close())
		assert.Equal(t, []byte{0xff, 0xff, 0xff, 0xff}, got, "the disk must not have been reformatted")
	})

	t.Run("unrecognised data is refused", func(t *testing.T) {
		dev, _ := loopImage(t)
		f, err := os.OpenFile(dev, os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteAt([]byte("application data, no filesystem"), 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		err = EnsureFormatted(ctx, "test", dev, "ext4")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "holds data")
	})

	t.Run("missing device is an error, not blank", func(t *testing.T) {
		err := EnsureFormatted(ctx, "test", "/dev/disk/by-id/does-not-exist", "ext4")
		require.Error(t, err)
	})

	t.Run("cancelled context is an error, not blank", func(t *testing.T) {
		dev, _ := loopImage(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		require.Error(t, EnsureFormatted(cctx, "test", dev, "ext4"))
		out, _ := exec.Command("blkid", "-p", dev).CombinedOutput()
		assert.NotContains(t, string(out), "TYPE=", "nothing may have been formatted")
	})
}

// A disk whose partition is mounted, as the host's own is, is refused before
// anything opens it.
func TestLinux_CheckUnused(t *testing.T) {
	requireLoop(t)
	blank, _ := loopImage(t)
	require.NoError(t, CheckUnused(blank), "a blank disk")

	dev, part := partitionedLoop(t)
	run(t, "mkfs.ext4", "-q", "-F", part)
	mnt := t.TempDir()
	run(t, "mount", part, mnt)
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })
	err := CheckUnused(dev)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partitions mounted at "+mnt)
	require.NoError(t, EnsureFormatted(context.Background(), "test", part, "ext4"), "a mounted filesystem is left alone")
}

// partitionedLoop attaches an image with one partition. Without udev, as in a
// container, it makes the partition's node itself.
func partitionedLoop(t *testing.T) (dev, part string) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "parted.img")
	f, err := os.Create(img)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(32<<20))
	require.NoError(t, f.Close())
	run(t, "sh", "-c", "echo ',,L' | sfdisk -q "+img)
	dev = run(t, "losetup", "--find", "--show", "--partscan", img)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", dev).Run() })
	part = dev + "p1"
	for i := 0; i < 20; i++ {
		if _, err := os.Stat(part); err == nil {
			return dev, part
		}
		time.Sleep(100 * time.Millisecond)
	}
	b, err := os.ReadFile(filepath.Join("/sys/class/block", filepath.Base(part), "dev"))
	require.NoError(t, err, "the kernel didn't scan the partition")
	var major, minor uint32
	_, err = fmt.Sscanf(strings.TrimSpace(string(b)), "%d:%d", &major, &minor)
	require.NoError(t, err)
	require.NoError(t, unix.Mknod(part, unix.S_IFBLK|0o660, int(unix.Mkdev(major, minor))))
	t.Cleanup(func() { _ = os.Remove(part) })
	return dev, part
}

func loopImage(t *testing.T) (dev, img string) {
	t.Helper()
	img = filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(img)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(32<<20))
	require.NoError(t, f.Close())
	dev = run(t, "losetup", "--find", "--show", img)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", dev).Run() })
	return dev, img
}

// requireLoop skips unless loop devices work here. In the privileged CI
// job RUNE_REQUIRE_PRIVILEGED_MOUNT turns the skip into a failure.
func requireLoop(t *testing.T) {
	t.Helper()
	skip := t.Skipf
	if os.Getenv("RUNE_REQUIRE_PRIVILEGED_MOUNT") != "" {
		skip = t.Fatalf
	}
	if unix.Geteuid() != 0 {
		skip("needs root for loop devices")
	}
	for _, bin := range []string{"mkfs.ext4", "losetup", "blkid", "sfdisk"} {
		if _, err := exec.LookPath(bin); err != nil {
			skip("needs %s", bin)
		}
	}
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	require.NoError(t, err, "%s %s: %s", name, strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

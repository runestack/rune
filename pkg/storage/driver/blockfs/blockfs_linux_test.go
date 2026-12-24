//go:build linux

package blockfs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/runestack/rune/pkg/storage/mountinfo"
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
	err = EnsureFormatted(context.Background(), "test", part, "ext4")
	require.Error(t, err, "drivers pass whole disks, so a partition is a wrong path")
	assert.Contains(t, err.Error(), "is a partition")
}

// A btrfs mount shows an anonymous device number, yet a mounted btrfs disk is
// known to be mounted, as each of its devices, and is never formatted.
func TestLinux_MountedBtrfs(t *testing.T) {
	requireLoop(t)
	if _, err := exec.LookPath("mkfs.btrfs"); err != nil {
		if os.Getenv("RUNE_REQUIRE_PRIVILEGED_MOUNT") != "" {
			t.Fatal("needs mkfs.btrfs")
		}
		t.Skip("needs mkfs.btrfs")
	}
	dev, _ := loopSized(t, 128<<20) // btrfs's smallest
	second, _ := loopSized(t, 128<<20)
	run(t, "mkfs.btrfs", "-q", "-f", "-d", "single", "-m", "single", dev, second)
	mnt := t.TempDir()
	run(t, "mount", "-o", "device="+second, dev, mnt)
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })

	for _, d := range []string{dev, second} {
		mounted, err := mountedOrHeld(d)
		require.NoError(t, err, d)
		assert.True(t, mounted, "%s is a device of the mounted file system", d)
		require.NoError(t, EnsureFormatted(context.Background(), "test", d, "ext4"))
	}
	top, err := mountinfo.MountedAt(mnt, dev)
	require.NoError(t, err)
	assert.True(t, top, "the visible mount is the disk it was mounted from")
}

// As runed runs, not root and not in the device's group, with CAP_CHOWN: the
// disk is formatted and then given back as it was.
func TestLinux_FormatsAsRunedAndGivesTheDiskBack(t *testing.T) {
	requireLoop(t)
	dev, _ := loopImage(t)
	ownedAsByUdev(t, dev)
	var before unix.Stat_t
	require.NoError(t, unix.Stat(dev, &before))

	asRuned(t, "format", dev)

	assert.Equal(t, "ext4", run(t, "blkid", "-p", "-s", "TYPE", "-o", "value", dev))
	var after unix.Stat_t
	require.NoError(t, unix.Stat(dev, &after))
	assert.Equal(t, [3]uint32{before.Uid, before.Gid, before.Mode}, [3]uint32{after.Uid, after.Gid, after.Mode}, "owner, group and mode as before")
}

// When runed may open the device already, as in its group, it doesn't take it
// over, so a refusal is passed on as it is: nothing set an owner back.
func TestLinux_RefusalWithoutTakeover(t *testing.T) {
	requireLoop(t)
	dev, _ := loopImage(t)
	asRuned(t, "refusal", dev, ownedAsByUdev(t, dev))
}

// ownedAsByUdev gives dev the owner, group and mode udev gives a disk, and
// returns the group. A udev event may set them at any moment, so a test that
// starts from others can see them change.
func ownedAsByUdev(t *testing.T, dev string) uint32 {
	t.Helper()
	gid := 6 // without a disk group, as in some containers, any will do
	if g, err := user.LookupGroup("disk"); err == nil {
		gid, err = strconv.Atoi(g.Gid)
		require.NoError(t, err)
	}
	require.NoError(t, os.Chown(dev, 0, gid))
	require.NoError(t, os.Chmod(dev, 0o660))
	return uint32(gid)
}

// asRuned runs TestLinux_AsRunedHelper as uid and gid 65534, also in groups,
// with CAP_CHOWN.
func asRuned(t *testing.T, what, dev string, groups ...uint32) {
	t.Helper()
	// The test binary sits in a directory only root can enter.
	self, err := os.Executable()
	require.NoError(t, err)
	dir, err := os.MkdirTemp("", "blockfs-as-runed")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	require.NoError(t, os.Chmod(dir, 0o755))
	bin := filepath.Join(dir, "blockfs.test")
	run(t, "cp", self, bin)

	cmd := exec.Command(bin, "-test.run=^TestLinux_AsRunedHelper$", "-test.count=1", "-test.v")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "BLOCKFS_AS_RUNED="+what, "BLOCKFS_AS_RUNED_DEV="+dev)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential:  &syscall.Credential{Uid: 65534, Gid: 65534, Groups: groups},
		AmbientCaps: []uintptr{unix.CAP_CHOWN},
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--- PASS: TestLinux_AsRunedHelper")
}

// Runs in the process asRuned starts.
func TestLinux_AsRunedHelper(t *testing.T) {
	dev := os.Getenv("BLOCKFS_AS_RUNED_DEV")
	if dev == "" {
		t.Skip("started by asRuned")
	}
	require.NotEqual(t, 0, os.Geteuid())
	switch os.Getenv("BLOCKFS_AS_RUNED") {
	case "format":
		require.Error(t, unix.Access(dev, unix.R_OK|unix.W_OK), "the disk isn't open to this user to begin with")
		require.NoError(t, EnsureFormatted(context.Background(), "test", dev, "ext4"))
	case "refusal":
		calls := 0
		err := withDevice(dev, func() error {
			calls++
			var st unix.Stat_t
			require.NoError(t, unix.Stat(dev, &st))
			assert.Equal(t, uint32(0), st.Uid, "not taken over")
			return fmt.Errorf("open %s: %w", dev, os.ErrPermission)
		})
		require.ErrorIs(t, err, os.ErrPermission)
		assert.Equal(t, 1, calls, "not retried")
		assert.NotContains(t, err.Error(), "changed back")
	default:
		t.Fatal("unknown case")
	}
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
	return loopSized(t, 32<<20)
}

func loopSized(t *testing.T, size int64) (dev, img string) {
	t.Helper()
	img = filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(img)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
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

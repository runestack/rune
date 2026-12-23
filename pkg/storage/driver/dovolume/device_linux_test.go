//go:build linux

package dovolume

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/runestack/rune/pkg/storage/driver"
)

// TestDevice_MountWithTheServiceRights formats, mounts and remounts a real
// block device through the driver. scripts/test_install.sh runs it with the
// installed runed unit's user, groups and capabilities, on a device that is
// root:disk 0660 like a cloud disk, so that the unit is shown to be enough.
func TestDevice_MountWithTheServiceRights(t *testing.T) {
	dev := os.Getenv("RUNE_TEST_BLOCK_DEVICE")
	if dev == "" {
		t.Skip("RUNE_TEST_BLOCK_DEVICE is not set")
	}
	ctx := context.Background()
	d := &doVolumeDriver{mounts: execMounter{}}
	target := filepath.Join(os.Getenv("RUNE_TEST_MOUNT_DIR"), "vol")
	opts := driver.MountOpts{Device: driver.DevicePath(dev), Target: driver.MountTarget(target), FsType: "ext4"}
	mount := func() unix.Statfs_t {
		t.Helper()
		got, err := d.Mount(ctx, driver.OpContext{}, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Unmount(ctx, driver.OpContext{}, got) })
		var st unix.Statfs_t
		if err := unix.Statfs(string(got), &st); err != nil || st.Type != unix.EXT4_SUPER_MAGIC || st.Flags&unix.ST_RDONLY != 0 {
			t.Fatalf("not a writable ext4 mount: type %#x, flags %#x, %v", st.Type, st.Flags, err)
		}
		if err := d.Unmount(ctx, driver.OpContext{}, got); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// A blank disk is formatted and mounted for writing. A formatted one is
	// checked, left as it is and mounted again: ext4 derives the filesystem ID
	// from the UUID that mkfs sets anew.
	first := mount()
	if again := mount(); again.Fsid != first.Fsid {
		t.Fatalf("formatted again: filesystem ID %v, was %v", again.Fsid, first.Fsid)
	}

	// A device mounted elsewhere isn't mounted again: a wrong path must not
	// reach a disk the host uses.
	got, err := d.Mount(ctx, driver.OpContext{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Unmount(ctx, driver.OpContext{}, got) })
	other := opts
	other.Target = driver.MountTarget(target + "-other")
	if again, err := d.Mount(ctx, driver.OpContext{}, other); err == nil || !strings.Contains(err.Error(), "mounted at "+target) {
		_ = d.Unmount(ctx, driver.OpContext{}, again)
		t.Fatalf("mounted it a second time: %v", err)
	}
}

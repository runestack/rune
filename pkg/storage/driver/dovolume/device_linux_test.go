//go:build linux

package dovolume

import (
	"context"
	"os"
	"path/filepath"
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

	// A blank disk is formatted, then mounted for writing.
	got, err := d.Mount(ctx, driver.OpContext{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(string(got), &st); err != nil || st.Type != unix.EXT4_SUPER_MAGIC || st.Flags&unix.ST_RDONLY != 0 {
		t.Fatalf("not a writable ext4 mount: type %#x, flags %#x, %v", st.Type, st.Flags, err)
	}
	formatted := fsUUID(t, dev)
	if err := d.Unmount(ctx, driver.OpContext{}, got); err != nil {
		t.Fatal(err)
	}

	// A formatted one is checked, left as it is and mounted again. The new
	// filesystem's root belongs to root, so the UUID shows what writing a file
	// as this user can't.
	if got, err = d.Mount(ctx, driver.OpContext{}, opts); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Unmount(ctx, driver.OpContext{}, got) }()
	if again := fsUUID(t, dev); string(again) != string(formatted) {
		t.Fatalf("formatted again: UUID %x, was %x", again, formatted)
	}
}

// fsUUID reads an ext4 superblock's UUID, which mkfs sets anew.
func fsUUID(t *testing.T, dev string) []byte {
	t.Helper()
	f, err := os.Open(dev)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	uuid := make([]byte, 16)
	if _, err := f.ReadAt(uuid, 1024+0x68); err != nil {
		t.Fatal(err)
	}
	return uuid
}

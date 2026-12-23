//go:build linux

package blockfs

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

// TestDevice_OwnerSetBack formats a device whose owner is set back between
// runed taking it over and opening it, as udev may. scripts/test_install.sh
// runs it as runed's unit runs, on a blank root:disk 0660 device.
func TestDevice_OwnerSetBack(t *testing.T) {
	dev := os.Getenv("RUNE_TEST_BLOCK_DEVICE")
	if dev == "" {
		t.Skip("RUNE_TEST_BLOCK_DEVICE is not set")
	}
	var st unix.Stat_t
	if err := unix.Stat(dev, &st); err != nil {
		t.Fatal(err)
	}
	setBack := func(times int) *int {
		taken := 0
		old := afterTake
		t.Cleanup(func() { afterTake = old })
		afterTake = func(string) {
			if taken++; taken <= times {
				if err := unix.Chown(dev, int(st.Uid), int(st.Gid)); err != nil {
					t.Fatal(err)
				}
			}
		}
		return &taken
	}
	formats := 0
	oldMkfs := mkfsFunc
	t.Cleanup(func() { mkfsFunc = oldMkfs })
	mkfsFunc = func(ctx context.Context, dev, fsType string) error { formats++; return oldMkfs(ctx, dev, fsType) }

	// Every time: it gives up, and says why.
	setBack(takeTries)
	err := EnsureFormatted(context.Background(), "test", dev, "ext4")
	if err == nil || !strings.Contains(err.Error(), "changed back each time") {
		t.Fatalf("got %v", err)
	}

	// Once: it takes it over again, and formats it, once.
	taken := setBack(1)
	if err := EnsureFormatted(context.Background(), "test", dev, "ext4"); err != nil {
		t.Fatal(err)
	}
	if *taken != 2 || formats != 1 {
		t.Fatalf("taken %d times, formatted %d times", *taken, formats)
	}
	setBack(0)
	if err := EnsureFormatted(context.Background(), "test", dev, "ext4"); err != nil || formats != 1 {
		t.Fatalf("formatted %d times: %v", formats, err)
	}
}

func TestModeAllows(t *testing.T) {
	cases := []struct {
		name         string
		mode         uint32
		owner, group uint32
		uid          int
		groups       []int
		want         bool
	}{
		{"root", 0o000, 0, 6, 0, nil, true},
		{"owner", 0o600, 1000, 6, 1000, nil, true},
		{"in the group", 0o660, 0, 6, 1000, []int{6}, true},
		{"not in the group", 0o660, 0, 6, 1000, []int{1000}, false},
		{"group may read only", 0o640, 0, 6, 1000, []int{6}, false},
		{"owner's bits alone count for the owner", 0o060, 1000, 6, 1000, []int{6}, false},
		{"others", 0o666, 0, 6, 1000, nil, true},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, modeAllows(c.mode, c.owner, c.group, c.uid, c.groups), c.name)
	}
}

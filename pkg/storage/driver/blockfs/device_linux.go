//go:build linux

package blockfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/runestack/rune/pkg/storage/mountinfo"
)

// device is a block device node runed opened with O_PATH, which reads nothing
// on the disk and is what its owner is changed through.
type device struct {
	path  string
	fd    int
	dev   mountinfo.Dev
	owner uint32 // before runed took it over
	taken bool
}

func openDevice(path string) (*device, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%s is not a block device", path)
	}
	rdev := uint64(st.Rdev) //nolint:unconvert // Rdev is not uint64 on every arch
	return &device{path: path, fd: fd, dev: mountinfo.Dev{Major: unix.Major(rdev), Minor: unix.Minor(rdev)}, owner: st.Uid}, nil
}

// take lets runed open the device for reading and writing. A cloud disk's node
// is root:disk 0660, and runed, which isn't in that group, takes it over with
// the CAP_CHOWN it has, keeping the group. Nothing is done when runed can open
// it already: as root, or in the disk group.
func (d *device) take() error {
	if unix.Access(d.path, unix.R_OK|unix.W_OK) == nil {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(d.fd, &st); err != nil {
		return err
	}
	if err := unix.Fchownat(d.fd, "", os.Geteuid(), int(st.Gid), unix.AT_EMPTY_PATH); err != nil {
		return fmt.Errorf("%s belongs to %d:%d, mode %o, and runed can't take it over: %w; runed needs CAP_CHOWN, or to be in the device's group",
			d.path, st.Uid, st.Gid, st.Mode&0o777, err)
	}
	d.taken = true
	return nil
}

// release gives the device back to its owner, unless udev has done so already,
// so that the host sees it as it was.
func (d *device) release() {
	var st unix.Stat_t
	if d.taken && unix.Fstat(d.fd, &st) == nil && int(st.Uid) == os.Geteuid() {
		_ = unix.Fchownat(d.fd, "", int(d.owner), int(st.Gid), unix.AT_EMPTY_PATH)
	}
	_ = unix.Close(d.fd)
}

// afterTake runs between taking the device and using it; tests reset the owner
// there, as udev may.
var afterTake = func(string) {}

// takeTries is how often an operation is tried while the device's owner keeps
// changing back.
const takeTries = 3

// withDevice runs op with the device taken over. udev sets a node's owner back
// on any change event, so a refusal is retried, each time after taking it
// again.
func withDevice(path string, op func() error) error {
	d, err := openDevice(path)
	if err != nil {
		return err
	}
	defer d.release()
	for try := 1; ; try++ {
		if err := d.take(); err != nil {
			return err
		}
		afterTake(path)
		err := op()
		if !denied(err) {
			return err
		}
		if try == takeTries {
			return fmt.Errorf("%w (its owner changed back each time runed took it over, %d times)", err, takeTries)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func denied(err error) bool {
	return err != nil && (errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "Permission denied"))
}

// usage reports where the device, or a partition of it, is mounted, and what
// holds it, such as LVM or RAID.
func usage(d mountinfo.Dev) (mounts, holders []string, err error) {
	devs := []mountinfo.Dev{d}
	sys := fmt.Sprintf("/sys/dev/block/%s", d)
	parts, _ := filepath.Glob(filepath.Join(sys, "*", "partition"))
	for _, p := range parts {
		var part mountinfo.Dev
		b, err := os.ReadFile(filepath.Join(filepath.Dir(p), "dev"))
		if err != nil {
			return nil, nil, err
		}
		if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d:%d", &part.Major, &part.Minor); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", p, err)
		}
		devs = append(devs, part)
	}
	for _, dv := range devs {
		at, err := mountinfo.MountPoints(dv)
		if err != nil {
			return nil, nil, err
		}
		mounts = append(mounts, at...)
		held, _ := filepath.Glob(fmt.Sprintf("/sys/dev/block/%s/holders/*", dv))
		for _, h := range held {
			holders = append(holders, filepath.Base(h))
		}
	}
	return mounts, holders, nil
}

// mountedOrHeld reports whether the device at path is mounted anywhere, and
// errs if something else holds it.
func mountedOrHeld(path string) (bool, error) {
	mounts, err := checkHeld(path)
	return len(mounts) > 0, err
}

// checkHeld errs if something holds the device, and says where it is mounted.
func checkHeld(path string) ([]string, error) {
	d, err := openDevice(path)
	if err != nil {
		return nil, err
	}
	defer d.release()
	mounts, holders, err := usage(d.dev)
	switch {
	case err != nil:
		return nil, fmt.Errorf("can't tell whether %s is in use: %w", path, err)
	case len(holders) > 0:
		return nil, fmt.Errorf("%s is in use by %s", path, strings.Join(holders, ", "))
	}
	return mounts, nil
}

// CheckUnused refuses a device that is mounted, or held by something such as
// LVM, so that a wrong device path never touches a disk the host uses. A
// driver calls it before it mounts a device that isn't mounted at its own
// target.
func CheckUnused(path string) error {
	mounts, err := checkHeld(path)
	if err == nil && len(mounts) > 0 {
		err = fmt.Errorf("%s is mounted at %s already; refusing to mount it again", path, strings.Join(mounts, ", "))
	}
	return err
}

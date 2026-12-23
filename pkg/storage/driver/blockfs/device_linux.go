//go:build linux

package blockfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	d := &device{path: path, fd: fd, dev: mountinfo.Dev{Major: unix.Major(rdev), Minor: unix.Minor(rdev)}, owner: st.Uid}
	if euid := os.Geteuid(); euid != 0 && int(st.Uid) == euid {
		// Only runed makes a device node its own, so this one is left from a
		// runed that stopped before it gave it back: root gets it back now.
		d.owner, d.taken = 0, true
	}
	return d, nil
}

// take lets runed open the device for reading and writing, and reports
// whether it changed the owner to do so. A cloud disk's node is root:disk
// 0660, and runed, which isn't in that group, takes it over with the
// CAP_CHOWN it has, keeping the group. Nothing is done when runed can open it
// already: as root, or in the disk group.
func (d *device) take() (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(d.fd, &st); err != nil {
		return false, err
	}
	if d.canOpen(&st) {
		return false, nil
	}
	if err := unix.Fchownat(d.fd, "", os.Geteuid(), int(st.Gid), unix.AT_EMPTY_PATH); err != nil {
		return false, fmt.Errorf("%s belongs to %d:%d, mode %o, and runed can't take it over: %w; runed needs CAP_CHOWN, or to be in the device's group",
			d.path, st.Uid, st.Gid, st.Mode&0o777, err)
	}
	d.taken = true
	return true, nil
}

// canOpen reports whether runed may open the node it holds for reading and
// writing. Kernels before 5.8 can't answer that for a descriptor, so there
// the node's mode decides.
func (d *device) canOpen(st *unix.Stat_t) bool {
	err := unix.Faccessat(d.fd, "", unix.R_OK|unix.W_OK, unix.AT_EMPTY_PATH|unix.AT_EACCESS)
	if err == nil || errors.Is(err, unix.EACCES) {
		return err == nil
	}
	groups, _ := os.Getgroups()
	return modeAllows(st.Mode, st.Uid, st.Gid, os.Geteuid(), append(groups, os.Getegid()))
}

// modeAllows reports whether a node's mode lets uid, in groups, read and
// write it. As in the kernel, only the owner's bits count for the owner.
func modeAllows(mode, owner, group uint32, uid int, groups []int) bool {
	if uid == 0 {
		return true
	}
	rw := uint32(0o6)
	switch {
	case int(owner) == uid:
		rw <<= 6
	case slices.Contains(groups, int(group)):
		rw <<= 3
	}
	return mode&rw == rw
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
		took, err := d.take()
		if err != nil {
			return err
		}
		afterTake(path)
		err = op()
		if !took || !denied(err) || !d.setBack() {
			return err
		}
		if try == takeTries {
			return fmt.Errorf("%w (its owner changed back each time runed took it over, %d times)", err, takeTries)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// setBack reports whether the device's owner is no longer runed, so that a
// refusal was udev's doing rather than, say, a security module's.
func (d *device) setBack() bool {
	var st unix.Stat_t
	return unix.Fstat(d.fd, &st) == nil && int(st.Uid) != os.Geteuid()
}

func denied(err error) bool {
	return err != nil && (errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "Permission denied"))
}

// usage reports where the device is mounted, where a partition of it is, and
// what holds it or a partition, such as LVM or RAID.
func usage(d mountinfo.Dev) (mounts, partMounts, holders []string, err error) {
	if mounts, err = mountinfo.MountPoints(d); err != nil {
		return nil, nil, nil, err
	}
	devs := []mountinfo.Dev{d}
	sys := fmt.Sprintf("/sys/dev/block/%s", d)
	parts, _ := filepath.Glob(filepath.Join(sys, "*", "partition"))
	for _, p := range parts {
		var part mountinfo.Dev
		b, err := os.ReadFile(filepath.Join(filepath.Dir(p), "dev"))
		if err != nil {
			return nil, nil, nil, err
		}
		if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d:%d", &part.Major, &part.Minor); err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", p, err)
		}
		at, err := mountinfo.MountPoints(part)
		if err != nil {
			return nil, nil, nil, err
		}
		partMounts = append(partMounts, at...)
		devs = append(devs, part)
	}
	for _, dv := range devs {
		held, _ := filepath.Glob(fmt.Sprintf("/sys/dev/block/%s/holders/*", dv))
		for _, h := range held {
			holders = append(holders, filepath.Base(h))
		}
	}
	return mounts, partMounts, holders, nil
}

// mountedOrHeld reports whether the device at path is mounted anywhere, and
// errs if something else holds it or it is a partition: drivers pass only
// whole disks, so a partition is a wrong path, likely to the host's own disk.
func mountedOrHeld(path string) (bool, error) {
	mounts, err := checkHeld(path)
	if err != nil {
		return false, err
	}
	if dev, err := mountinfo.DeviceOf(path); err == nil {
		if _, err := os.Stat(fmt.Sprintf("/sys/dev/block/%s/partition", dev)); err == nil {
			return false, fmt.Errorf("%s is a partition, not a whole disk", path)
		}
	}
	return len(mounts) > 0, nil
}

// checkHeld errs if something holds the device or a partition of it is
// mounted: neither is ever a disk of runed's. It says where the device itself
// is mounted.
func checkHeld(path string) ([]string, error) {
	d, err := openDevice(path)
	if err != nil {
		return nil, err
	}
	defer d.release()
	mounts, partMounts, holders, err := usage(d.dev)
	switch {
	case err != nil:
		return nil, fmt.Errorf("can't tell whether %s is in use: %w", path, err)
	case len(holders) > 0:
		return nil, fmt.Errorf("%s is in use by %s", path, strings.Join(holders, ", "))
	case len(partMounts) > 0:
		return nil, fmt.Errorf("%s has partitions mounted at %s", path, strings.Join(partMounts, ", "))
	}
	return mounts, nil
}

// CheckUnused refuses a device that something such as LVM holds, or whose
// partitions are mounted, as the host's own disk is. A driver calls it before
// it mounts a device. Where the device itself may be mounted already is for
// the caller to judge: runed mounts one disk at two of its paths.
func CheckUnused(path string) error {
	_, err := checkHeld(path)
	return err
}

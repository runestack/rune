//go:build !windows

package store

import "golang.org/x/sys/unix"

// diskSpace returns what is free for ordinary users and the size of the disk
// that holds path, in bytes.
func diskSpace(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	size := uint64(st.Bsize) //nolint:gosec,unconvert // the type differs by platform, and a block size is positive
	return st.Bavail * size, st.Blocks * size, nil
}

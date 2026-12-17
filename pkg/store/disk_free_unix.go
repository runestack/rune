//go:build !windows

package store

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// allocated is what a file takes up on disk. Badger's logs are sparse, so
// their size says nothing.
func allocated(path string) uint64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Blocks) * 512 //nolint:gosec // never negative
	}
	return 0
}

// readDiskSpace returns what is free for ordinary users and the size of the
// disk that holds path, in bytes.
func readDiskSpace(path string) (free, total uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	if st.Blocks == 0 {
		return 0, 0, errors.New("the filesystem doesn't report its size")
	}
	size := uint64(st.Bsize) //nolint:gosec,unconvert // the type differs by platform, and a block size is positive
	return st.Bavail * size, st.Blocks * size, nil
}

//go:build !windows

package local

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A pipe can't make openDir wait, and nothing but a directory is opened at all.
const (
	openDir  = syscall.O_NONBLOCK | syscall.O_DIRECTORY | syscall.O_NOCTTY
	openFile = syscall.O_NONBLOCK | syscall.O_NOCTTY
)

// fileState is a file at one moment. Two names with the same one are links to
// one file. The times are in it because a new file can get the inode of a
// deleted one.
type fileState struct {
	dev, ino uint64
	size     int64
	mod, chg unix.Timespec
}

// linkedFile returns the state of f, and whether it has other names.
func linkedFile(f *os.File) (state fileState, linked bool) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return state, false
	}
	return fileState{uint64(st.Dev), st.Ino, st.Size, st.Mtim, st.Ctim}, st.Nlink > 1 //nolint:gosec,unconvert // the type differs by platform
}

// nextData returns where f's next data after off starts and ends, both size at
// most. The end is always further than off, or it is size: f may be changing.
func nextData(f *os.File, off, size int64) (start, end int64) {
	const atLeast = 4096
	start, err := unix.Seek(int(f.Fd()), off, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) {
		return size, size
	}
	if err != nil {
		return off, size // this file system doesn't say
	}
	end, err = unix.Seek(int(f.Fd()), start, unix.SEEK_HOLE)
	if err != nil {
		end = size
	}
	return min(start, size), min(max(end, start+atLeast), size)
}

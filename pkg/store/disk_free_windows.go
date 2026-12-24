package store

import "errors"

func readDiskSpace(string) (free, total uint64, err error) {
	return 0, 0, errors.New("not supported on Windows")
}

func allocated(string) uint64 { return 0 }

func readDiskFiles(string) (free, total uint64, ok bool) { return 0, 0, false }

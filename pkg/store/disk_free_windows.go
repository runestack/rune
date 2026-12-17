package store

import "errors"

func diskSpace(string) (free, total uint64, err error) {
	return 0, 0, errors.New("not supported on Windows")
}

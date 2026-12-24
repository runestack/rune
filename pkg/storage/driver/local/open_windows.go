//go:build windows

package local

import "os"

// No volume driver runs on Windows; this keeps the package building.
const openDir, openFile = 0, 0

type fileState struct{}

func linkedFile(*os.File) (fileState, bool) { return fileState{}, false }

func nextData(_ *os.File, off, size int64) (start, end int64) { return off, size }

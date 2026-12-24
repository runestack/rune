package local

import (
	"os"

	"golang.org/x/sys/unix"
)

// flush writes everything on dir's file system to disk, so that a rename after
// it can't survive a power cut without the files. Syncing them one by one
// would take minutes for a volume with many small files.
func flush(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return os.NewSyscallError("syncfs", unix.Syncfs(int(f.Fd())))
}

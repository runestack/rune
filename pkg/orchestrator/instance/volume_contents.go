package instance

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
)

type contents int

const (
	noDirectory contents = iota
	nothing
	someData
)

// lookInside says what the directory sub of m's volume holds. It returns
// os.ErrPermission if runed can't read it, which says nothing about what's in
// there: a database, a step or fsUser can have closed it.
func lookInside(m initMount, sub string) (contents, error) {
	dir := filepath.Join(m.Source, sub)
	holds, err := readContents(dir)
	if !errors.Is(err, os.ErrPermission) || m.shared {
		return holds, err
	}
	if lerr := letIn(m.Source, func() { holds, err = readContents(dir) }); lerr != nil {
		return 0, lerr
	}
	return holds, err
}

func readContents(dir string) (contents, error) {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return noDirectory, nil
	case errors.Is(err, syscall.ENOTDIR):
		return someData, nil
	case err != nil:
		return 0, err
	// A new ext4 filesystem has lost+found.
	case slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != "lost+found" }):
		return someData, nil
	}
	return nothing, nil
}

// emptied reports whether none of subs holds anything.
func emptied(m initMount, subs []string) bool {
	return !slices.ContainsFunc(subs, func(sub string) bool {
		holds, err := lookInside(m, sub)
		return err != nil || holds == someData
	})
}

var lettingIn sync.Mutex

// letIn lets runed read the directory root while look runs. runed isn't root on
// a normal install, but it may change owners and modes. It does so through its
// own group, so nobody else gets in. Others who rely on the directory's group
// are shut out meanwhile, so it isn't for volumes in use.
func letIn(root string, look func()) (err error) {
	lettingIn.Lock()
	defer lettingIn.Unlock()
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	_, gid, ok := unixOwner(info)
	if !ok {
		return os.ErrPermission
	}
	defer func() {
		// The mode first: chmod drops the setgid bit for a group runed isn't in.
		if rerr := errors.Join(os.Chmod(root, info.Mode()), os.Chown(root, -1, gid)); rerr != nil && err == nil {
			err = fmt.Errorf("restore the owner and mode of %s: %w", root, rerr)
		}
	}()
	if err := os.Chown(root, -1, os.Getegid()); err != nil {
		return err
	}
	if err := os.Chmod(root, info.Mode()|0o550); err != nil {
		return err
	}
	look()
	return nil
}

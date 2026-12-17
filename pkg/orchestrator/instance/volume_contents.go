package instance

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
)

// lookInside lists the directory sub of m's volume; one that doesn't exist is
// empty. It returns os.ErrPermission if runed can't read it, which says nothing
// about what's in there: a database, a step or fsUser can have closed it.
func lookInside(m initMount, sub string) ([]os.DirEntry, error) {
	dir := filepath.Join(m.Source, sub)
	entries, err := readContents(dir)
	if !errors.Is(err, os.ErrPermission) || m.shared {
		return entries, err
	}
	if lerr := letIn(m.Source, func() { entries, err = readContents(dir) }); lerr != nil {
		return nil, lerr
	}
	return entries, err
}

func readContents(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if errors.Is(err, syscall.ENOTDIR) {
		info, err := os.Stat(dir)
		if err != nil {
			return nil, err
		}
		return []os.DirEntry{fs.FileInfoToDirEntry(info)}, nil
	}
	entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool {
		return e.Name() == "lost+found" // a new ext4 filesystem has it
	})
	for i, e := range entries {
		if info, ierr := e.Info(); ierr == nil { // now, while runed may
			entries[i] = fs.FileInfoToDirEntry(info)
		}
	}
	return entries, err
}

// whatIsLeft sums up what subs hold: the name, size and time of each entry. A
// change deeper down goes unnoticed.
func whatIsLeft(m initMount, subs []string) (sum string, empty bool, err error) {
	h, empty := sha256.New(), true
	for _, sub := range slices.Sorted(slices.Values(subs)) {
		entries, err := lookInside(m, sub)
		if err != nil {
			return "", false, err
		}
		fmt.Fprintf(h, "%q\n", sub)
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				return "", false, err
			}
			empty = false
			fmt.Fprintf(h, "%q %s %d %d\n", e.Name(), info.Mode().Type(), info.Size(), info.ModTime().UnixNano())
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), empty, nil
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

package local

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"syscall"
)

// volumeTree is for reading a volume that may change at any moment:
// everything is opened relative to the volume's directory and can't lead out of
// it, and opening never waits.
type volumeTree struct{ *os.Root }

var errNotRegular = errors.New("not a regular file")

// openTree opens dir. Unlike what is in it, its own path stays what it is.
func openTree(dir string) (volumeTree, error) {
	root, err := os.OpenRoot(dir)
	return volumeTree{root}, err
}

// walk is fs.WalkDir for the tree. The entries' Info doesn't fail.
func (t volumeTree) walk(fn fs.WalkDirFunc) error { return fs.WalkDir(t, ".", fn) }

// Open implements fs.FS.
func (t volumeTree) Open(name string) (fs.File, error) {
	return t.OpenFile(name, os.O_RDONLY|nonBlock, 0)
}

// Stat implements fs.StatFS.
func (t volumeTree) Stat(name string) (fs.FileInfo, error) { return t.Lstat(name) }

// ReadDir implements fs.ReadDirFS.
func (t volumeTree) ReadDir(name string) ([]fs.DirEntry, error) {
	const maxPath = 4096 // as Linux has it, or a deep tree would take forever
	if len(name) > maxPath {
		return nil, &fs.PathError{Op: "open", Path: name[:64] + "…", Err: syscall.ENAMETOOLONG}
	}
	dir, err := t.OpenFile(name, os.O_RDONLY|nonBlock, 0)
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close() // now, so that a deep tree doesn't take a descriptor per level
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	entries := make([]fs.DirEntry, 0, len(names))
	for _, n := range names {
		info, err := t.Lstat(path.Join(name, n))
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, fs.FileInfoToDirEntry(info))
	}
	return entries, nil
}

// openRegular opens a file, or returns errNotRegular. It asks the open file, as
// what is at name can change until then.
func (t volumeTree) openRegular(name string) (*os.File, fs.FileInfo, error) {
	f, err := t.OpenFile(name, os.O_RDONLY|nonBlock, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: name, Err: errNotRegular}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// copied is what there is to say about a copy.
type copied struct {
	leftOut int    // pipes, sockets and devices
	owners  owners // of the originals; the copy belongs to runed's user
}

// copyTree copies the directory src to dst. It leaves out pipes, sockets and
// devices, which have no data of the volume, and counts them. A file that is
// deleted before its turn isn't in the copy.
func copyTree(src, dst string) (did copied, err error) {
	from, err := openTree(src)
	if err != nil {
		return copied{}, err
	}
	defer from.Close()
	top, err := from.Lstat(".")
	if err != nil {
		return copied{}, err
	}
	if err := os.MkdirAll(dst, top.Mode().Perm()); err != nil {
		return copied{}, err
	}
	to, err := os.OpenRoot(dst)
	if err != nil {
		return copied{}, err
	}
	defer to.Close()
	did.owners = owners{}
	did.owners.add(top)
	err = from.walk(func(name string, entry fs.DirEntry, err error) error {
		if name == "." {
			return err
		}
		if err != nil {
			return unlessGone(err)
		}
		if info, err := entry.Info(); err == nil && hasCopy(entry.Type()) {
			did.owners.add(info)
		}
		ok, err := copyEntry(from, to, name, entry)
		if !ok && err == nil {
			did.leftOut++
		}
		return err
	})
	if err != nil {
		return copied{}, fmt.Errorf("copy %q: %w", src, err)
	}
	return did, nil
}

func hasCopy(t fs.FileMode) bool { return t == 0 || t == fs.ModeDir || t == fs.ModeSymlink }

// copyEntry returns false for what has no data to copy.
func copyEntry(from volumeTree, to *os.Root, name string, entry fs.DirEntry) (copied bool, err error) {
	switch entry.Type() {
	case fs.ModeDir:
		info, err := entry.Info()
		if err != nil {
			return true, err
		}
		return true, to.MkdirAll(name, info.Mode().Perm())
	case fs.ModeSymlink:
		link, err := from.Readlink(name)
		if err != nil {
			return true, unlessGone(err)
		}
		return true, to.Symlink(link, name)
	case 0:
		in, info, err := from.openRegular(name)
		if errors.Is(err, errNotRegular) {
			return false, nil
		}
		if err != nil {
			return true, unlessGone(err)
		}
		defer in.Close()
		return true, copyFile(in, to, name, info.Mode().Perm())
	default:
		return false, nil
	}
}

func unlessGone(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func copyFile(in io.Reader, to *os.Root, name string, perm fs.FileMode) error {
	out, err := to.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

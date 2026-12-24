package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"syscall"

	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/types"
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

// Open implements fs.FS. The walk doesn't need it, and it couldn't be used safely.
func (t volumeTree) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: errors.ErrUnsupported}
}

// Stat implements fs.StatFS.
func (t volumeTree) Stat(name string) (fs.FileInfo, error) { return t.Lstat(name) }

// ReadDir implements fs.ReadDirFS.
func (t volumeTree) ReadDir(name string) ([]fs.DirEntry, error) {
	const maxPath = 4096 // as Linux has it, or a deep tree would take forever
	if len(name) > maxPath {
		return nil, &fs.PathError{Op: "open", Path: name[:64] + "…", Err: syscall.ENAMETOOLONG}
	}
	dir, err := t.OpenFile(name, os.O_RDONLY|openDir, 0)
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

func checkRegular(f *os.File, name string) error {
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: name, Err: errNotRegular}
	}
	return err
}

// treeCopy copies a directory that may change at any moment. It always ends: a
// file is copied up to the size it has when it's opened, and room stops the rest.
type treeCopy struct {
	ctx  context.Context
	from volumeTree
	to   *os.Root
	// room returns an error if there is no room for bytes more. It can be nil.
	room func(bytes int64) error
	// linked has the first copy of each file with several names.
	linked map[fileState]string
	copied
}

// copied is what there is to say about a copy.
type copied struct {
	leftOut int    // pipes, sockets and devices
	changed int    // what became something else before its turn, maybe with data
	owners  owners // of the originals; the copy belongs to runed's user
}

// note is what people should know about the copy. Without a message there is nothing.
func (did copied) note() (reason, message string) {
	ownersNotKept := did.owners.notKept()
	if did.changed == 0 {
		return types.SnapshotReasonOwnersNotKept, ownersNotKept
	}
	message = fmt.Sprintf("%d of the volume's files, directories or links became something else during the snapshot and aren't in it, "+
		"so data may be missing. Take it again while the service is stopped", did.changed)
	if ownersNotKept == "" {
		return types.SnapshotReasonFilesLeftOut, message
	}
	return types.SnapshotReasonOwnersNotKept, message + ". Also, " + ownersNotKept
}

// copyTree copies the directory src to dst. It leaves out pipes, sockets and
// devices, which have no data of the volume, and what turns into something else
// before its turn, and counts both. What is deleted before its turn isn't in the
// copy.
func copyTree(ctx context.Context, src, dst string, checkDisk driver.CheckDisk) (did copied, err error) {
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
	c := &treeCopy{ctx: ctx, from: from, to: to, linked: map[fileState]string{}, copied: copied{owners: owners{}}}
	c.owners.add(top)
	if checkDisk != nil {
		c.room = func(bytes int64) error { return checkDisk(dst, bytes) }
	}
	err = from.walk(func(name string, entry fs.DirEntry, err error) error {
		if name == "." {
			return err
		}
		if err != nil {
			return c.unlessChanged(err)
		}
		if err := c.mayGoOn(0); err != nil {
			return err
		}
		if info, err := entry.Info(); err == nil && hasCopy(entry.Type()) {
			c.owners.add(info)
		}
		return c.entry(name, entry)
	})
	if err != nil {
		return copied{}, fmt.Errorf("copy %q: %w", src, err)
	}
	return c.copied, nil
}

func hasCopy(t fs.FileMode) bool { return t == 0 || t == fs.ModeDir || t == fs.ModeSymlink }

// mayGoOn returns an error if the copy has to stop before it writes bytes more.
func (c *treeCopy) mayGoOn(bytes int64) error {
	var err error
	if c.ctx.Err() != nil {
		err = fmt.Errorf("runed is stopping: %w", c.ctx.Err())
	} else if c.room != nil {
		err = c.room(bytes)
	}
	if err != nil {
		return fmt.Errorf("the copy was stopped and removed again: %w", err)
	}
	return nil
}

func (c *treeCopy) entry(name string, entry fs.DirEntry) error {
	switch entry.Type() {
	case fs.ModeDir:
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return c.to.MkdirAll(name, info.Mode().Perm())
	case fs.ModeSymlink:
		link, err := c.from.Readlink(name)
		if errors.Is(err, syscall.EINVAL) { // not a link any more
			c.changed++
			return nil
		}
		if err != nil {
			return c.unlessChanged(err)
		}
		return c.to.Symlink(link, name)
	case 0:
		in, err := c.from.openIfRegular(name)
		if errors.Is(err, errNotRegular) {
			c.changed++
			return nil
		}
		if err != nil {
			return c.unlessChanged(err)
		}
		defer in.Close()
		return c.file(in, name)
	default:
		c.leftOut++
		return nil
	}
}

// unlessChanged returns err, unless it only means that something was deleted
// since it was listed, or is in a directory that isn't one any more.
func (c *treeCopy) unlessChanged(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if errors.Is(err, syscall.ENOTDIR) {
		c.changed++
		return nil
	}
	return err
}

func (c *treeCopy) file(in *os.File, name string) error {
	state, linked := linkedFile(in)
	if first := c.linked[state]; linked && first != "" && c.to.Link(first, name) == nil {
		return nil // or else it gets a copy of its own
	}
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := c.to.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if err := errors.Join(c.data(out, in, info.Size()), out.Close()); err != nil {
		return err
	}
	if linked {
		c.linked[state] = name
	}
	return nil
}

// data copies up to size bytes, and leaves out holes.
func (c *treeCopy) data(out, in *os.File, size int64) error {
	const step = 16 << 20 // how much goes between two checks
	for off := int64(0); off < size; {
		start, end := nextData(in, off, size)
		for off = start; off < end; {
			n := min(step, end-off)
			if err := c.mayGoOn(n); err != nil {
				return err
			}
			if err := copyAt(out, in, off, n); err != nil {
				return err
			}
			off += n
		}
	}
	info, err := in.Stat()
	if err != nil {
		return err
	}
	return out.Truncate(min(size, info.Size())) // it may be shorter by now
}

func copyAt(out, in *os.File, off, n int64) error {
	if _, err := in.Seek(off, io.SeekStart); err != nil {
		return err
	}
	if _, err := out.Seek(off, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.CopyN(out, in, n); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

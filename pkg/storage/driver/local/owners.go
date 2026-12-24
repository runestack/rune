package local

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/storage/driver"
)

// runedUID is replaced in tests, which can't change the owner of a file.
var runedUID = os.Geteuid

const snapshotDocs = "https://docs.runestack.io/cli/snapshot"

// foreignOwner returns the owner of the file or directory that err is about, if
// err is there because it belongs to another user than runed's. It has to be dir or
// something in it; a relative path in err is one in dir.
func foreignOwner(dir string, err error) (uid int, ok bool) {
	var pathErr *fs.PathError
	if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &pathErr) {
		return 0, false
	}
	info, statErr := lstatIn(dir, pathErr.Path)
	if statErr != nil {
		return 0, false
	}
	uid, ok = ownerOf(info)
	return uid, ok && uid != runedUID()
}

// lstatIn is os.Lstat for dir and what is in it. No link leads it out of dir.
func lstatIn(dir, name string) (fs.FileInfo, error) {
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return nil, err
		}
		name = rel
	}
	if name == "." {
		return os.Lstat(dir) // runed may be unable to open it
	}
	tree, err := openTree(dir)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	return tree.Lstat(name)
}

// snapshotError says what to do if runed can't read the volume's files.
func snapshotError(volume, dir string, err error) error {
	uid, ok := foreignOwner(dir, err)
	if !ok {
		return err
	}
	return fmt.Errorf("runed can't read all files of volume %s, as they belong to another user (uid %d). "+
		"Back up a database with its own dump instead, such as pg_dump. See %s: %w", volume, uid, snapshotDocs, err)
}

// deleteError says that dir still has the volume's files. A new volume with the
// same name uses the same directory, so deleting it by hand is only safe while
// there is none.
func deleteError(opctx driver.OpContext, dir string, err error) error {
	why, there := "", "there is a volume with this name"
	if uid, ok := foreignOwner(dir, err); ok {
		why = fmt.Sprintf(" runed can't delete them, as they belong to another user (uid %d).", uid)
	}
	if v := opctx.Volume; v != nil {
		there = fmt.Sprintf("`rune get volume %s -n %s` finds a volume", v.Name, v.Namespace)
	}
	return fmt.Errorf("files of the deleted volume %s are still in %s.%s "+
		"If %s, leave the directory alone: that volume uses it now. "+
		"Otherwise delete it yourself, or a new volume with this name will have the files: %w",
		volumeName(opctx, dir), dir, why, there, err)
}

// owners collects who the files of a volume belong to.
type owners map[int]bool

func (o owners) add(info fs.FileInfo) {
	if uid, ok := ownerOf(info); ok {
		o[uid] = true
	}
}

// notKept says what a restore changes, or is empty if everything belongs to
// runed's user anyway.
func (o owners) notKept() string {
	var uids []int
	for uid := range o {
		if uid != runedUID() {
			uids = append(uids, uid)
		}
	}
	if len(uids) == 0 {
		return ""
	}
	slices.Sort(uids)
	const most = 3
	names := make([]string, 0, most+1)
	for _, uid := range uids[:min(most, len(uids))] {
		names = append(names, fmt.Sprintf("uid %d", uid))
	}
	if len(uids) > most {
		names = append(names, "others")
	}
	return fmt.Sprintf("the snapshot doesn't keep file owners: files of %s belong to runed's user (uid %d) after a restore. "+
		"A container that doesn't run as root may first need an init step that changes the owner with chown. See %s",
		strings.Join(names, ", "), runedUID(), snapshotDocs)
}

package local

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// runedUID is replaced in tests, which can't change the owner of a file.
var runedUID = os.Geteuid

const snapshotDocs = "https://docs.runestack.io/cli/snapshot"

// foreignOwner returns the owner of the file or directory that err is about, if
// err is there because it belongs to another user than runed's.
func foreignOwner(err error) (uid int, ok bool) {
	var pathErr *fs.PathError
	if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &pathErr) {
		return 0, false
	}
	info, statErr := os.Lstat(pathErr.Path)
	if statErr != nil {
		return 0, false
	}
	uid, ok = ownerOf(info)
	return uid, ok && uid != runedUID()
}

// snapshotError says what to do if runed may not read the volume's files.
func snapshotError(volume string, err error) error {
	uid, ok := foreignOwner(err)
	if !ok {
		return err
	}
	return fmt.Errorf("runed may not read all files of volume %s, as they belong to another user (uid %d). "+
		"Back up a database with its own dump instead, such as pg_dump. See %s: %w", volume, uid, snapshotDocs, err)
}

// deleteError says that dir still has the volume's files.
func deleteError(volume, dir string, err error) error {
	why := ""
	if uid, ok := foreignOwner(err); ok {
		why = fmt.Sprintf(" runed may not delete them, as they belong to another user (uid %d).", uid)
	}
	return fmt.Errorf("files of the deleted volume %s are still in %s.%s "+
		"Delete them yourself, or a new volume with this name will have them: %w", volume, dir, why, err)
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

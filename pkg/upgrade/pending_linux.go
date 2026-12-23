//go:build linux

package upgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func pendingPath() string   { return filepath.Join(stateDir, "pending.json") }
func workDir() string       { return filepath.Join(stateDir, "work") }
func backupDir() string     { return filepath.Join(stateDir, "backup") }
func runedUnitPath() string { return filepath.Join(unitDir, runedUnit) }

const reserveName = "reserve"

// emptyWorkDir leaves only the reserve.
func emptyWorkDir() {
	entries, _ := os.ReadDir(workDir())
	for _, e := range entries {
		if e.Name() != reserveName {
			_ = os.RemoveAll(filepath.Join(workDir(), e.Name()))
		}
	}
}

// How far an upgrade got.
const (
	stepPrepared  = "prepared"  // backed up; nothing replaced yet
	stepReplacing = "replacing" // some files may be new and some old
	stepReplaced  = "replaced"  // all files are new; not known to be healthy
)

// pending records an upgrade from before the first file is replaced until its
// outcome is final.
type pending struct {
	From string `json:"from"` // "" if the installed binary didn't say
	To   string `json:"to"`
	// Downgrade means that root's permit was used up for this.
	Downgrade bool   `json:"downgrade"`
	Step      string `json:"step"`
	// HasApplier: the target can apply upgrades itself.
	HasApplier bool   `json:"hasApplier"`
	Runed      string `json:"runed"`    // path of the installed binary
	RunedSHA   string `json:"runedSHA"` // digest of the new one
	Files      []kept `json:"files"`    // what a rollback puts back
	Note       string `json:"note,omitempty"`
	Cause      string `json:"cause,omitempty"` // why it is being rolled back

	// Only until the files are replaced, so not in the record.
	newRune, newRuned string
	unit              LiveUnit
}

// rune is the CLI's path: beside runed.
func (p *pending) rune() string { return filepath.Join(filepath.Dir(p.Runed), "rune") }

// from names the old version for people.
func (p *pending) from() string {
	if p.From == "" {
		return "the previous build"
	}
	return p.From
}

// kept is a file as it was before the upgrade.
type kept struct {
	Path   string      `json:"path"`
	Backup string      `json:"backup"` // "" if the file didn't exist
	Mode   os.FileMode `json:"mode"`
}

func makeStateDir() error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return checkRootOwned(stateDir)
}

// lockState takes the lock that the applier, a resume and the installers use,
// so that only one of them replaces files. It goes with the process. Unless
// told to wait, it gives up after lockPatience with errLocked: an installer
// holds it for minutes, and the CLI is waiting to hear why nothing happens.
func lockState(wait bool) error {
	if err := makeStateDir(); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	stateLock = f // keep it open
	if wait {
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	for end := time.Now().Add(lockPatience); ; time.Sleep(lockPatience / 10) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if time.Now().After(end) {
			return errLocked
		}
	}
}

// lockPatience is long enough for a resume at boot that has nothing to do.
var lockPatience = 10 * time.Second

var errLocked = errors.New("another upgrade, or an installer such as upgrade-server.sh, is working on this host right now; nothing was changed. Retry once it has finished")

var stateLock *os.File

// readPending returns the unfinished upgrade, or nil if there is none.
func readPending() (*pending, error) {
	b, err := os.ReadFile(pendingPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p pending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", pendingPath(), err)
	}
	return &p, nil
}

func (p *pending) save(step string) error {
	p.Step = step
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return writeSynced(pendingPath(), b, 0o600)
}

// clear forgets the upgrade: its outcome is final.
func (p *pending) clear() error {
	if err := os.Remove(pendingPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncDir(stateDir)
}

// discard is clear, and removes the backups too: nothing needs them any more.
func (p *pending) discard() error {
	if err := p.clear(); err != nil {
		return err
	}
	_ = os.RemoveAll(backupDir()) // the next upgrade tries again
	_ = syncDir(stateDir)         // or a power cut brings them back
	return nil
}

// keep backs up files for a rollback.
func (p *pending) keep(paths ...string) error {
	if err := os.RemoveAll(backupDir()); err != nil {
		return err
	}
	if err := os.Mkdir(backupDir(), 0o700); err != nil {
		return err
	}
	p.Files = nil
	for _, path := range paths {
		fi, err := os.Stat(path)
		if os.IsNotExist(err) {
			p.Files = append(p.Files, kept{Path: path})
			continue
		}
		if err != nil {
			return err
		}
		k := kept{Path: path, Backup: filepath.Join(backupDir(), filepath.Base(path)), Mode: fi.Mode().Perm()}
		if err := copySynced(path, k.Backup, k.Mode); err != nil {
			return fmt.Errorf("backing up %s: %w", path, err)
		}
		p.Files = append(p.Files, k)
	}
	return nil
}

// restore puts every file back as it was.
func (p *pending) restore() error {
	var errs []error
	for _, k := range p.Files {
		_ = os.Remove(tempName(k.Path)) // of a copy that was cut short
		if k.Backup == "" {
			if err := os.Remove(k.Path); !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		// A full disk must not fail a rollback that has nothing to put back.
		now, err := SHA256File(k.Path)
		old, berr := SHA256File(k.Backup)
		if err != nil || berr != nil || now != old {
			errs = append(errs, k.putBack())
		}
	}
	return errors.Join(errs...)
}

// putBack copies the backup. If that fails, for instance on a full disk, the
// backup itself becomes the file. Not the first choice: it would keep the SELinux
// label of the directory it was in.
func (k kept) putBack() error {
	err := copySynced(k.Backup, k.Path, k.Mode)
	if err == nil {
		return nil
	}
	tmp := tempName(k.Path)
	if lerr := os.Link(k.Backup, tmp); lerr != nil {
		return errors.Join(err, lerr)
	}
	if rerr := os.Rename(tmp, k.Path); rerr != nil {
		_ = os.Remove(tmp)
		return errors.Join(err, rerr)
	}
	return syncDir(filepath.Dir(k.Path))
}

// copySynced replaces dst with a copy of src that survives a power cut.
func copySynced(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return replaceSynced(dst, mode, func(out *os.File) error {
		_, err := io.Copy(out, in)
		return err
	})
}

func writeSynced(dst string, b []byte, mode os.FileMode) error {
	return replaceSynced(dst, mode, func(out *os.File) error {
		_, err := out.Write(b)
		return err
	})
}

// tempName is fixed, so that what a power cut leaves behind can be cleared.
func tempName(dst string) string {
	return filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".new")
}

func replaceSynced(dst string, mode os.FileMode, fill func(*os.File) error) (err error) {
	name := tempName(dst)
	if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(name)
		}
	}()
	if err := fill(tmp); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dst))
}

// syncDir is a variable only for tests.
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

//go:build linux

package upgrade

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Applier is the root side of `rune upgrade`: it takes a staged upgrade, checks
// it against the release's published checksums, replaces the binaries, restarts
// runed and watches it, and rolls back if it doesn't come up. systemd starts it
// as root's own copy of runed, at ApplierPath.
//
// The staging directory belongs to the unprivileged service user, so nothing in
// it is believed: files are taken through checked descriptors into a directory
// only root can write, and verified there.
type Applier struct {
	StagingDir string // <data-dir>/upgrade, from the unit's ExecStart

	// Replaced in tests.
	fetchSums  func(ctx context.Context, tag string) (Checksums, error)
	readUnit   func() (LiveUnit, error)
	serviceUID func() (uint32, error)
	healthy    func(ctx context.Context, address func() (string, error), version string, requireReady bool, budget, holdDown time.Duration) error

	cutShort bool // the run before this one was killed
}

// NewApplier returns the applier for a staging directory.
func NewApplier(stagingDir string) *Applier {
	return &Applier{
		StagingDir: stagingDir,
		fetchSums: func(ctx context.Context, tag string) (Checksums, error) {
			return FetchChecksums(ctx, &http.Client{Timeout: 2 * time.Minute}, tag)
		},
		readUnit:   readLiveUnit,
		serviceUID: serviceUID,
		healthy:    waitHealthy,
	}
}

const (
	verifyBudget         = 180 * time.Second
	rollbackVerifyBudget = 60 * time.Second
	// After a rollback, a shorter watch: there is nothing to go back to.
	rollbackHoldDown = 10 * time.Second
	// maxCrashes is how often runed may crash while it starts. One or two can
	// have a passing cause.
	maxCrashes = 3
)

func logf(format string, args ...any) {
	// The oneshot's stdout is the journal; plain lines beat JSON for the
	// operator reading `journalctl -u runed-upgrade`.
	fmt.Printf("[apply-upgrade] "+format+"\n", args...)
}

// Apply runs one upgrade end to end. The returned error is for the exit code;
// what runed and the CLI see is the result file, written on every path.
func (a *Applier) Apply(ctx context.Context) error {
	p, err := a.begin(false)
	if err != nil {
		a.dropStaged()
		return record("failed", "", "", err)
	}
	defer os.RemoveAll(workDir())
	// Or a restarted runed would report the last upgrade's result as this one's.
	// Not in a resume, which also runs after every failure.
	if err := os.Remove(filepath.Join(resultDir, resultName)); err != nil && !os.IsNotExist(err) {
		a.dropStaged()
		return err
	}
	if p != nil {
		// Both may start at boot. The unfinished one comes first, and what was
		// staged meanwhile was staged against a version that may not stay.
		logf("an earlier upgrade wasn't finished; dropping the staged one")
		a.dropStaged()
		return a.finishInterrupted(ctx, p)
	}

	// It removes the staged files whatever happens.
	m, tarball, err := a.consume()
	if err != nil {
		return record("failed", "", "", fmt.Errorf("taking the staged upgrade: %w", err))
	}
	logf("staged upgrade to %s (staged %s)", m.Version, m.StagedAt.Format(time.RFC3339))

	p, skip, err := a.prepare(ctx, m, tarball)
	if err != nil {
		// Nothing has been replaced up to here.
		return record("failed", p.From, m.Version, err)
	}
	if skip != "" {
		logf("nothing to do: %s", skip)
		_ = record("noop", p.From, m.Version, errors.New(skip))
		return nil
	}
	if err := a.replace(p); err != nil {
		return a.rollback(ctx, p, err)
	}
	return a.conclude(ctx, p)
}

// Resume finishes or undoes an upgrade that a reboot or a crash cut short.
func (a *Applier) Resume(ctx context.Context) error {
	p, err := a.begin(true)
	if err != nil {
		return record("failed", "", "", err)
	}
	defer os.RemoveAll(workDir())
	if p == nil && a.cutShort {
		if _, err := os.Lstat(filepath.Join(a.StagingDir, readyName)); err == nil {
			return nil // systemd starts it again
		}
		if _, _, err := ReadResult(); err == nil {
			return nil // it was killed when all was done
		}
		// The result says the upgrade failed; this run did its part, so its unit
		// doesn't show as failed.
		_ = record("failed", "", "", errors.New("the upgrade was cut short before anything was replaced; nothing changed"))
		return nil
	}
	if p == nil {
		return nil
	}
	return a.finishInterrupted(ctx, p)
}

// begin takes the lock, clears what an earlier run left, and returns the
// unfinished upgrade, if there is one.
func (a *Applier) begin(wait bool) (*pending, error) {
	if err := os.MkdirAll(resultDir, 0o755); err != nil {
		return nil, err
	}
	if err := checkRootOwned(resultDir); err != nil {
		return nil, err
	}
	if err := lockState(wait); err != nil {
		return nil, err
	}
	// Only now: until it has the lock, another run may be using the directory.
	// Each removes it at its end, unless it is killed.
	_, err := os.Lstat(workDir())
	a.cutShort = err == nil
	if err := os.RemoveAll(workDir()); err != nil {
		return nil, err
	}
	if err := os.Mkdir(workDir(), 0o700); err != nil {
		return nil, err
	}
	// Space for a rollback to write its record in, if the disk is full by then.
	_ = os.WriteFile(filepath.Join(workDir(), reserveName), make([]byte, 1<<20), 0o600)
	return readPending()
}

func (a *Applier) finishInterrupted(ctx context.Context, p *pending) error {
	logf("the upgrade from %s to %s was interrupted (%s)", p.from(), p.To, p.Step)
	switch p.Step {
	case stepPrepared:
		if p.Downgrade {
			if v, _, err := readPermitFile(permitPath); err == nil && v == p.To {
				_ = os.Remove(permitPath)
			}
		}
		if err := p.discard(); err != nil {
			return record("failed", p.From, p.To, err)
		}
		_ = record("failed", p.From, p.To, errors.New("the upgrade was interrupted before anything was replaced; nothing changed"))
		return nil
	case stepReplaced:
		if err := startInstalled(p); err != nil {
			return a.rollback(ctx, p, err)
		}
		return a.conclude(ctx, p)
	default:
		cause := "the upgrade was interrupted while files were being replaced"
		if p.Cause != "" {
			cause = p.Cause
		}
		return a.rollback(ctx, p, errors.New(cause))
	}
}

// prepare decides whether the staged upgrade may go ahead, and leaves
// everything ready to replace files: the new binaries verified in the work
// directory, the old files backed up, and the record written. A non-empty skip
// says why there is nothing to do. p.From is set even with an error.
func (a *Applier) prepare(ctx context.Context, m *Manifest, tarball string) (p *pending, skip string, err error) {
	p = &pending{To: m.Version}
	unit, err := a.readUnit()
	if err != nil {
		return p, "", err
	}
	if err = unit.Check(); err != nil {
		return p, "", err
	}
	p.Runed = unit.BinaryPath
	// The installed binary is the only record of the version that can't go
	// stale. An error leaves it empty: a source build records none.
	if p.From, err = InstalledVersion(p.Runed); err != nil {
		logf("%v", err)
	}
	if m.Stale(time.Now()) {
		// A crash while staging must not start an old upgrade at the next boot.
		return p, "it was staged too long ago", nil
	}
	if m.Version == p.From {
		return p, alreadyInstalled(m.Version), nil
	}
	if p.Downgrade = needsPermit(m.Version, p.From); p.Downgrade {
		if err := a.checkPermit(m.Version, p.From); err != nil {
			return p, "", err
		}
	}

	newRune, newRuned, err := a.verifyAndUnpack(ctx, m, tarball)
	if err != nil {
		return p, "", err
	}
	// Run as root, like the applier: it's the release's own runed, by its
	// checksum, and it only parses its flags.
	if err := checkRuns(ctx, "runed", m.Version, newRuned, nil, "-version"); err != nil {
		return p, "", err
	}
	if p.RunedSHA, err = SHA256File(newRuned); err != nil {
		return p, "", err
	}
	if p.HasApplier, err = HasApplier(newRuned); err != nil {
		return p, "", err
	}
	p.newRune, p.newRuned, p.unit = newRune, newRuned, unit

	// The backups first: the record names them. Then the record, then the
	// permit, so that a reboot in between can't use the permit twice.
	if err := p.keep(p.rune(), p.Runed, runedUnitPath()); err != nil {
		_ = p.discard()
		return p, "", err
	}
	if err := p.save(stepPrepared); err != nil {
		_ = p.discard()
		return p, "", err
	}
	if p.Downgrade {
		if err := os.Remove(permitPath); err != nil {
			_ = p.discard()
			return p, "", fmt.Errorf("using up %s: %w", permitPath, err)
		}
		_ = syncDir(filepath.Dir(permitPath))
	}
	return p, "", nil
}

// replace puts the new files in place. An error means: roll back.
func (a *Applier) replace(p *pending) error {
	if err := p.save(stepReplacing); err != nil {
		return err
	}
	if !p.HasApplier {
		// Nothing may start an upgrade once the old release is in place.
		logf("%s can't apply upgrades; stopping %s", p.To, UpgradePathUnit)
		if err := systemctl("stop", UpgradePathUnit); err != nil {
			return err
		}
	}
	oldTemplate, oldErr := printUnit(p.unit)
	if err := copySynced(p.newRune, p.rune(), 0o755); err != nil {
		return err
	}
	if err := copySynced(p.newRuned, p.Runed, 0o755); err != nil {
		return err
	}
	emptyWorkDir() // the new server may need the space
	logf("installed the %s binaries in %s", p.To, filepath.Dir(p.Runed))
	if p.HasApplier {
		newTemplate, err := printUnit(p.unit)
		p.Note = refreshRunedUnit(oldTemplate, newTemplate, errors.Join(oldErr, err))
	}
	if err := p.save(stepReplaced); err != nil {
		return err
	}
	return restartRuned()
}

// conclude decides the outcome of an upgrade whose files are all in place.
func (a *Applier) conclude(ctx context.Context, p *pending) error {
	if err := a.healthy(ctx, a.address, p.To, true, verifyBudget, HoldDown); err != nil {
		return a.rollback(ctx, p, err)
	}
	if err := a.updateApplier(p); err != nil {
		logf("⚠️  %v", err)
		p.Note = joinNotes(p.Note, err.Error())
	}
	_ = writeResult("success", p.From, p.To, p.Note)
	// Before the record: a work directory without one means that nothing was
	// replaced, and a power cut must not leave that behind.
	_ = os.RemoveAll(workDir())
	if err := p.discard(); err != nil {
		return err
	}
	// upgrade-server.sh's note of a run that was cut short. Its backups are older
	// than the version that works now. Last: until the record is gone, this
	// upgrade can still be rolled back.
	_ = os.Remove(filepath.Join(stateDir, "unfinished"))
	logf("✅ upgrade to %s complete", p.To)
	return nil
}

// updateApplier makes the units and root's copy match the release that just
// proved healthy. Only now, so that a bad release never replaces the applier
// that has to undo it.
func (a *Applier) updateApplier(p *pending) error {
	if !p.HasApplier {
		return disarm()
	}
	got, err := SHA256File(p.Runed)
	if err != nil {
		return err
	}
	if err := VerifyDigest(got, p.RunedSHA); err != nil {
		return fmt.Errorf("%s changed since it was installed, so `rune upgrade` keeps its old helper: %w", p.Runed, err)
	}
	cmd := exec.Command(p.Runed, "install-upgrader") // #nosec G204 -- root's own binary, digest checked above
	cmd.Env = append(os.Environ(), "HOME=/root")     // systemd doesn't set it; the default data dir depends on it
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("setting this host up for the next `rune upgrade`: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *Applier) rollback(ctx context.Context, p *pending, cause error) error {
	if hostStopping() {
		// Then systemd cancels the restart, which says nothing about the release.
		// The record stays, so the next boot goes on from there.
		logf("the host is shutting down (%v); the next boot goes on with the upgrade", cause)
		return cause
	}
	logf("❌ %v", cause)
	logf("rolling back to %s", p.from())
	_ = os.RemoveAll(workDir()) // the space is needed now
	// So that a resume goes on with this, and doesn't take files that are partly
	// old again for the new release.
	p.Cause = cause.Error()
	if err := p.save(stepReplacing); err != nil {
		logf("⚠️  %v", err)
	}
	if err := p.restore(); err != nil {
		// The record stays, so the next boot tries again.
		return record("failed", p.From, p.To, fmt.Errorf("%w; rolling back failed too: %w; the old files are in %s", cause, err, backupDir()))
	}
	rerr := startInstalled(p)
	if !p.HasApplier {
		if err := systemctl("start", UpgradePathUnit); err != nil {
			logf("⚠️  %v", err)
		}
	}
	if rerr == nil {
		// Answering is enough: there is nothing better to go back to.
		rerr = a.healthy(ctx, a.address, p.From, false, rollbackVerifyBudget, rollbackHoldDown)
	}
	outcome, reason := "rolled-back", cause
	if rerr != nil {
		outcome, reason = "failed", fmt.Errorf("%w; %s is back in place but didn't come up: %w; its files are also in %s", cause, p.from(), rerr, backupDir())
	}
	err := record(outcome, p.From, p.To, reason)
	forget := p.discard
	if rerr != nil {
		forget = p.clear
	}
	if cerr := forget(); cerr != nil {
		logf("⚠️  %v", cerr)
	} else if rerr == nil {
		logf("rolled back to %s and verified", p.from())
	}
	return err
}

// record writes the result file and returns the reason, for the exit code.
func record(outcome, from, to string, reason error) error {
	logf("%s: %v", outcome, reason)
	_ = writeResult(outcome, from, to, reason.Error())
	return reason
}

func writeResult(outcome, from, to, reason string) error {
	return WriteResult(Result{Outcome: outcome, FromVersion: from, ToVersion: to, Reason: reason, FinishedAt: time.Now().UTC()})
}

func joinNotes(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// startInstalled restarts runed unless it runs the installed files already, as
// after a boot: it may be starting the containers, and a restart would cancel that.
func startInstalled(p *pending) error {
	if runsInstalled(p.Runed) {
		logf("%s already runs the installed version", runedUnit)
		return nil
	}
	return restartRuned()
}

// hostStopping is a variable only for tests.
var hostStopping = func() bool {
	out, _ := exec.Command("systemctl", "is-system-running").Output() // fails unless all is well
	return strings.TrimSpace(string(out)) == "stopping"
}

// runsInstalled is a variable only for tests.
var runsInstalled = func(runed string) bool {
	s := readRunedState()
	if s.pid == 0 || s.needsReload {
		return false
	}
	running, err := os.Stat(fmt.Sprintf("/proc/%d/exe", s.pid))
	if err != nil {
		return false
	}
	installed, err := os.Stat(runed)
	return err == nil && os.SameFile(running, installed)
}

func restartRuned() error {
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	// A release that kept crashing may have used up the starts systemd allows.
	_ = systemctl("reset-failed", runedUnit)
	logf("restarting %s; the API drops here", runedUnit)
	return systemctl("restart", runedUnit)
}

// checkPermit refuses a downgrade that root hasn't allowed.
func (a *Applier) checkPermit(target, installed string) error {
	permit, err := readPermit(permitPath)
	if err != nil {
		return err
	}
	if permit != target {
		why := whyPermit(target, installed)
		if v, _, _ := readPermitFile(permitPath); v == target {
			why += ", and the permission for it isn't from the last hour"
		}
		return fmt.Errorf("%s, so it takes root's permission, once; run:  %s   and retry within an hour", why, PermitCommand(target))
	}
	return nil
}

// consume moves manifest+tarball into the work directory via validated fds and
// removes ready/manifest/tarball from the staging dir — on EVERY outcome.
// An error that left `ready` behind would make systemd refire the oneshot
// in a loop until the path unit trips its trigger limit and lands in
// failed state, after which no future upgrade ever fires; a failed consume
// must therefore still consume the trigger (the operator re-stages).
func (a *Applier) consume() (*Manifest, string, error) {
	// The staging directory itself is rune-writable, so even the unlinks
	// must not traverse it by path (a swapped-in symlink would point
	// root's unlinkat elsewhere): open it once and do everything through the
	// dirfd. If rune replaced the whole directory, `ready` stays where it is;
	// systemd's trigger limit then ends the loop.
	dirfd, uid, err := a.openStaging()
	if err != nil {
		return nil, "", err
	}
	defer syscall.Close(dirfd)
	defer unlinkStaged(dirfd)

	manifestBytes, err := consumeFileAt(dirfd, a.StagingDir, manifestName, uid, "")
	if err != nil {
		return nil, "", err
	}
	tarLocal := filepath.Join(workDir(), tarballName)
	if _, err := consumeFileAt(dirfd, a.StagingDir, tarballName, uid, tarLocal); err != nil {
		return nil, "", err
	}

	m, err := parseManifest(manifestBytes)
	if err != nil {
		return nil, "", err
	}
	return m, tarLocal, nil
}

func unlinkStaged(dirfd int) {
	// By the open descriptor, not by path, and whatever rune made of them: a
	// directory called `ready` would start the applier for ever. What is in a
	// directory is none of the applier's business, so that is only renamed.
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", dirfd))
	if err != nil {
		logf("⚠️  %v", err)
		return
	}
	defer root.Close()
	for _, name := range []string{readyName, manifestName, tarballName} {
		err := root.Remove(name)
		if err == nil || os.IsNotExist(err) {
			continue
		}
		if err := root.Rename(name, fmt.Sprintf("%s.%d", name, time.Now().UnixNano())); err != nil {
			logf("⚠️  %v", err)
		}
	}
}

// dropStaged removes a staged upgrade without looking at it.
func (a *Applier) dropStaged() {
	dirfd, _, err := a.openStaging()
	if err != nil {
		return // most often it isn't there
	}
	defer syscall.Close(dirfd)
	unlinkStaged(dirfd)
}

// openStaging opens the staging directory if it belongs to the service user.
// That user chooses where the data directory is, so without the check, it could
// have root delete files in a directory of somebody else's.
func (a *Applier) openStaging() (dirfd int, uid uint32, err error) {
	if uid, err = a.serviceUID(); err != nil {
		return 0, 0, err
	}
	dirfd, err = syscall.Open(a.StagingDir, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("staging dir: %w", err)
	}
	var st syscall.Stat_t
	if err = syscall.Fstat(dirfd, &st); err == nil && st.Uid != uid {
		err = fmt.Errorf("owned by uid %d, but runed runs as uid %d", st.Uid, uid)
	}
	if err != nil {
		_ = syscall.Close(dirfd)
		return 0, 0, fmt.Errorf("staging dir %s: %w", a.StagingDir, err)
	}
	return dirfd, uid, nil
}

// serviceUID is the user id that runed.service runs as.
func serviceUID() (uint32, error) {
	unit, err := readLiveUnit()
	if err != nil || unit.User == "" {
		return 0, err
	}
	// Not os/user, which knows only /etc/passwd in a static build.
	out, err := exec.Command("id", "-u", "--", unit.User).Output() // #nosec G204 -- from runed's own unit
	if err != nil {
		return 0, fmt.Errorf("looking up runed's user %s: %w", unit.User, err)
	}
	uid, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
	return uint32(uid), err
}

// consumeFileAt opens name relative to the staging dirfd with O_NOFOLLOW,
// validates the fd (regular file, owned by the staging dir's owner, link
// count 1) and either returns its bytes (dst=="") or copies the fd's
// content to dst (root-owned, O_EXCL). It never touches a staging path by
// name — the service user owns those inodes and can swap them at any
// moment; the fd is the only trustworthy handle.
func consumeFileAt(dirfd int, dir, name string, wantUID uint32, dst string) ([]byte, error) {
	// Non-blocking, or opening a named pipe would wait for ever.
	fd, err := syscall.Openat(dirfd, name, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %s/%s: %w", dir, name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s/%s: not a regular file", dir, name)
	}
	if st.Uid != wantUID {
		return nil, fmt.Errorf("%s/%s: owned by uid %d, want %d", dir, name, st.Uid, wantUID)
	}
	if st.Nlink != 1 {
		return nil, fmt.Errorf("%s/%s: link count %d, want 1 (hardlink games)", dir, name, st.Nlink)
	}
	if dst == "" {
		return io.ReadAll(io.LimitReader(f, 1<<20))
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	n, err := io.Copy(out, io.LimitReader(f, maxArtifactBytes+1))
	if err != nil {
		_ = os.Remove(dst)
		return nil, err
	}
	if n > maxArtifactBytes {
		_ = os.Remove(dst)
		// Refuse rather than truncate: a silently truncated copy would
		// die later as a misleading digest mismatch.
		return nil, fmt.Errorf("%s/%s exceeds the %dMB consume cap", dir, name, maxArtifactBytes>>20)
	}
	return nil, nil
}

// verifyAndUnpack compares root's copy of the tarball with the digest in the
// release's checksums.txt, which this root process fetches itself over TLS from
// a host fixed in the code. Nothing the service user wrote is involved.
//
// It still trusts GitHub, and that nobody replaced the release's files: the
// digest comes from the same place as the tarball, so it catches a damaged or
// swapped staging file, not a malicious release.
func (a *Applier) verifyAndUnpack(ctx context.Context, m *Manifest, tarLocal string) (newRune, newRuned string, err error) {
	cs, err := a.fetchSums(ctx, m.Version)
	if err != nil {
		return "", "", err
	}
	want, err := cs.Digest(ServerAsset(runtime.GOARCH))
	if err != nil {
		return "", "", err
	}
	got, err := SHA256File(tarLocal)
	if err != nil {
		return "", "", err
	}
	if err := VerifyDigest(got, want); err != nil {
		return "", "", fmt.Errorf("staged tarball: %w", err)
	}
	logf("sha256 verified against %s from the %s release", ChecksumsAsset, m.Version)

	newRune = filepath.Join(workDir(), "rune")
	newRuned = filepath.Join(workDir(), "runed")
	if err := untarBinaries(tarLocal, map[string]string{"rune": newRune, "runed": newRuned}); err != nil {
		return "", "", err
	}
	_ = os.Remove(tarLocal) // the backups need the space
	return newRune, newRuned, nil
}

// refreshRunedUnit brings runed.service up to the new release's template if that
// differs from the old release's. A unit that isn't exactly the old template is
// the operator's, whether they changed a limit or wrote all of it: it stays, and
// the note says so.
func refreshRunedUnit(oldTemplate, newTemplate string, err error) (note string) {
	if err != nil {
		return leftUnchanged(err.Error())
	}
	path := runedUnitPath()
	b, err := os.ReadFile(path)
	current := string(b)
	if unitSettings(newTemplate) == unitSettings(oldTemplate) || unitSettings(newTemplate) == unitSettings(current) {
		return ""
	}
	if err != nil {
		return leftUnchanged(err.Error())
	}
	if unitSettings(current) != unitSettings(oldTemplate) {
		return leftUnchanged("it isn't what the old release would have written; compare it with `runed print-systemd`")
	}
	if err := writeSynced(path, []byte(newTemplate), 0o644); err != nil {
		return leftUnchanged(err.Error())
	}
	logf("refreshed %s; changes:", path)
	journalDiff(current, newTemplate)
	return ""
}

// printUnit asks the installed runed for its unit template, with the settings
// this host uses.
func printUnit(unit LiveUnit) (string, error) {
	user, group := unit.User, unit.Group
	if user == "" {
		user = "root"
	}
	if group == "" {
		group = user
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, unit.BinaryPath, "print-systemd", "--user", user, "--group", group, // #nosec G204 -- root's own binary
		"--binary", unit.BinaryPath, "--config", unit.ConfigPath).Output()
	if err != nil {
		return "", fmt.Errorf("asking runed for its unit template: %w", err)
	}
	return string(out), nil
}

// unitSettings is a unit file without comments and blank lines.
func unitSettings(unit string) string {
	var lines []string
	for _, l := range strings.Split(unit, "\n") {
		if l = strings.TrimSpace(l); l != "" && l[0] != '#' && l[0] != ';' {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

func leftUnchanged(reason string) string {
	runedUnitPath := runedUnitPath()
	note := "left " + runedUnitPath + " unchanged: " + reason
	logf("⚠️  %s", note)
	logf("    apply any new directives by hand, or use a drop-in under %s.d/", runedUnitPath)
	return note
}

// address is where runed listens now. A restart may have changed it, so it is
// asked for each time.
func (a *Applier) address() (string, error) {
	unit, err := a.readUnit()
	if err != nil {
		return "", err
	}
	return unit.address()
}

// waitHealthy waits until the server answers with the version wanted ("" accepts
// any) and, if requireReady, doesn't say that it is still starting. Then it
// watches it for holdDown: a crash-looping runed answers for a few seconds each
// time, and a release may crash later in its start.
func waitHealthy(ctx context.Context, address func() (string, error), version string, requireReady bool, budget, holdDown time.Duration) error {
	ask := func() *generated.GetServerVersionResponse {
		addr, err := address()
		if err != nil {
			return nil
		}
		return serverVersion(ctx, addr)
	}
	s := newStart(version, requireReady, budget, time.Now(), readRunedState())
	for {
		state, stateErr := runedStateNow()
		up, err := s.look(time.Now(), ask(), state)
		if err != nil {
			return err
		}
		if up {
			if stateErr == nil {
				s.atReady = &state
			}
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	logf("the server answers as %s; watching it for %s", version, holdDown)
	if err := s.hold(ctx, ask, runedStateNow, holdDown, holdPoll); err != nil {
		return err
	}
	logf("the server stayed healthy as %s for %s", version, holdDown)
	return nil
}

// holdPoll is how often hold looks. A variable only for tests.
var holdPoll = 3 * time.Second

// hold watches a server that has just answered well, for d. It gives up at the
// first restart or wrong version, so that a crash rolls back at once, and after
// three looks in a row without a good answer. A look that ends the watch on a
// bad answer is followed by more, until one is good or there are three.
func (s *start) hold(ctx context.Context, ask func() *generated.GetServerVersionResponse, state func() (runedState, error), d, poll time.Duration) error {
	before := s.baseline(state)
	end := time.Now().Add(d)
	bad := 0
	for {
		wait := poll
		if left := time.Until(end); left > 0 && left < wait {
			wait = left
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		now, err := state()
		if err == nil && restartedSince(&before, now) {
			return fmt.Errorf("runed restarted within %s of answering as %s", d, s.version)
		}
		resp := ask()
		switch {
		case resp != nil && !s.right(resp):
			return fmt.Errorf("the server answered as %s, then as %q", s.version, resp.GetVersion())
		case s.good(resp) && err == nil:
			bad = 0
		default:
			if bad++; bad >= 3 {
				return fmt.Errorf("the server answered as %s, then stopped answering well within %s", s.version, d)
			}
		}
		if bad == 0 && !time.Now().Before(end) {
			return nil
		}
	}
}

// baseline is what hold compares systemd's later states with. A state systemd
// didn't give is no evidence of a restart, so without one now it is the state
// when the server answered ready, or else the count when it was started.
func (s *start) baseline(state func() (runedState, error)) runedState {
	if now, err := state(); err == nil {
		return now
	}
	if s.atReady != nil {
		return *s.atReady
	}
	return runedState{restarts: s.restarts}
}

// restartedSince says whether runed restarted between before and now. A
// baseline without a pid takes now's, if nothing else changed.
func restartedSince(before *runedState, now runedState) bool {
	if before.pid == 0 && now.restarts == before.restarts && !now.failed {
		*before = now
		return false
	}
	return now.failed || now.restarts != before.restarts || (before.pid != 0 && now.pid != before.pid)
}

// start follows a runed that was just started, and decides when to give up.
type start struct {
	version      string
	requireReady bool
	budget       time.Duration // for a server that doesn't answer as version

	began, deadline time.Time
	restarts        int         // systemd's count at the beginning
	atReady         *runedState // systemd's state when it first answered ready, if it said
	// starting is since when the server answers as version but isn't ready.
	starting, logged time.Time
}

func newStart(version string, requireReady bool, budget time.Duration, now time.Time, state runedState) *start {
	return &start{version: version, requireReady: requireReady, budget: budget, began: now, deadline: now.Add(budget), restarts: state.restarts}
}

func (s *start) right(resp *generated.GetServerVersionResponse) bool {
	return resp != nil && (s.version == "" || resp.GetVersion() == s.version)
}

func (s *start) good(resp *generated.GetServerVersionResponse) bool {
	return s.right(resp) && (!s.requireReady || resp.Ready == nil || resp.GetReady())
}

// look takes the server's latest answer, nil if there was none. An error means
// that it's time to give up.
func (s *start) look(now time.Time, resp *generated.GetServerVersionResponse, state runedState) (up bool, err error) {
	if state.failed || state.restarts-s.restarts >= maxCrashes {
		return false, fmt.Errorf("runed keeps crashing as %s", s.version)
	}
	if s.good(resp) {
		return true, nil
	}
	if s.right(resp) {
		// It works, and is only not ready yet. Cloud volumes can take minutes
		// to mount, and the old release would have to wait for them too.
		if s.starting.IsZero() {
			s.starting = now
		}
		s.deadline = now.Add(s.budget)
		if limit := s.began.Add(StartingBudget); s.deadline.After(limit) {
			s.deadline = limit
		}
		if now.Sub(s.logged) >= time.Minute {
			s.logged = now
			logf("the server answers as %s and is still starting, for instance mounting volumes; waiting up to %s", s.version, StartingBudget)
		}
	}
	switch {
	case !now.After(s.deadline):
		return false, nil
	case s.right(resp):
		return false, fmt.Errorf("the server answers as %s, but wasn't ready after %s", s.version, StartingBudget)
	case !s.starting.IsZero():
		return false, fmt.Errorf("the server answered as %s, then stopped answering before it was ready", s.version)
	default:
		return false, fmt.Errorf("the server did not answer as %s within %s", s.version, s.budget)
	}
}

// serverVersion asks once, with TLS and without: which one the server speaks
// may depend on the release. The certificate isn't checked, because this only
// reads a version from a server that this host's own unit started.
func serverVersion(ctx context.Context, addr string) *generated.GetServerVersionResponse {
	for _, creds := range []credentials.TransportCredentials{
		insecure.NewCredentials(),
		credentials.NewTLS(&tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}), // #nosec G402 -- see above
	} {
		// A new connection each time: a kept one waits longer and longer
		// between attempts while runed is down.
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
		if err != nil {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		resp, err := generated.NewHealthServiceClient(conn).GetServerVersion(cctx, &generated.GetServerVersionRequest{})
		cancel()
		_ = conn.Close()
		if err == nil {
			return resp
		}
	}
	return nil
}

// runedState is what systemd knows about runed's restarts.
type runedState struct {
	restarts    int
	failed      bool // systemd has given up on starting it
	pid         int  // 0: not running
	needsReload bool // its unit has changed on disk
}

func readRunedState() runedState {
	s, _ := runedStateNow()
	return s
}

// runedStateNow is runed's state, or why systemctl didn't give it.
func runedStateNow() (runedState, error) {
	out, err := exec.Command("systemctl", "show", runedUnit, "-p", "NRestarts", "-p", "ActiveState", "-p", "MainPID", "-p", "NeedDaemonReload").Output()
	var s runedState
	if err != nil {
		return s, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch k, v, _ := strings.Cut(line, "="); k {
		case "NRestarts":
			s.restarts, _ = strconv.Atoi(v)
		case "ActiveState":
			s.failed = v == "failed"
		case "MainPID":
			s.pid, _ = strconv.Atoi(v)
		case "NeedDaemonReload":
			s.needsReload = v == "yes"
		}
	}
	return s, nil
}

// systemctl is a variable only for tests.
var systemctl = func(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func parseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parsing upgrade manifest: %w", err)
	}
	if m.Version == "" {
		return nil, fmt.Errorf("upgrade manifest has no version")
	}
	// The version is interpolated into the release URL this applier fetches
	// its checksums from — the anchor for everything it installs. A version
	// that is not a semver tag could redirect that fetch, so it never
	// reaches DownloadURL unparsed.
	if err := CheckTarget(m.Version); err != nil {
		return nil, fmt.Errorf("upgrade manifest: %w", err)
	}
	return &m, nil
}

func journalDiff(oldContent, newContent string) {
	oldLines := strings.Split(oldContent, "\n")
	newLines := strings.Split(newContent, "\n")
	oldSet := make(map[string]bool, len(oldLines))
	for _, l := range oldLines {
		oldSet[l] = true
	}
	newSet := make(map[string]bool, len(newLines))
	for _, l := range newLines {
		newSet[l] = true
	}
	for _, l := range oldLines {
		if !newSet[l] && strings.TrimSpace(l) != "" {
			logf("  - %s", l)
		}
	}
	for _, l := range newLines {
		if !oldSet[l] && strings.TrimSpace(l) != "" {
			logf("  + %s", l)
		}
	}
}

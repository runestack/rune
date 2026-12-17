//go:build linux

package upgrade

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/runestack/rune/internal/config"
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
	fetchSums func(ctx context.Context, tag string) (Checksums, error)
	readUnit  func() (LiveUnit, error)
	healthy   func(ctx context.Context, addr, version string, requireReady bool, budget time.Duration) error
}

// NewApplier returns the applier for a staging directory.
func NewApplier(stagingDir string) *Applier {
	return &Applier{
		StagingDir: stagingDir,
		fetchSums: func(ctx context.Context, tag string) (Checksums, error) {
			return FetchChecksums(ctx, &http.Client{Timeout: 2 * time.Minute}, tag)
		},
		readUnit: readLiveUnit,
		healthy:  waitHealthy,
	}
}

const (
	verifyBudget         = 180 * time.Second
	verifyHoldDown       = 10 * time.Second
	rollbackVerifyBudget = 60 * time.Second
)

func logf(format string, args ...any) {
	// The oneshot's stdout is the journal; plain lines beat JSON for the
	// operator reading `journalctl -u runed-upgrade`.
	fmt.Printf("[apply-upgrade] "+format+"\n", args...)
}

// Apply runs one upgrade end to end. The returned error is for the exit code;
// what runed and the CLI see is the result file, written on every path.
func (a *Applier) Apply(ctx context.Context) error {
	p, err := a.begin()
	if err != nil {
		a.dropStaged()
		return record("failed", "", "", err)
	}
	if p != nil {
		// Both may start at boot. The unfinished one comes first, and what was
		// staged meanwhile was staged against a version that may not stay.
		logf("an earlier upgrade wasn't finished; dropping the staged one")
		a.dropStaged()
		return a.finishInterrupted(ctx, p)
	}

	// Copied, not renamed: the staging dir and /run are different
	// filesystems. It removes the staged files whatever happens.
	m, tarball, err := a.consume()
	if err != nil {
		return record("failed", "", "", fmt.Errorf("taking the staged upgrade: %w", err))
	}
	defer os.Remove(tarball)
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
	p, err := a.begin()
	if err != nil {
		return record("failed", "", "", err)
	}
	if p == nil {
		return nil
	}
	return a.finishInterrupted(ctx, p)
}

// begin takes the lock and returns the unfinished upgrade, if there is one.
func (a *Applier) begin() (*pending, error) {
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return nil, err
	}
	if err := checkRootOwned(workdir); err != nil {
		return nil, err
	}
	if err := lockState(); err != nil {
		return nil, err
	}
	return readPending()
}

func (a *Applier) finishInterrupted(ctx context.Context, p *pending) error {
	logf("the upgrade from %s to %s was interrupted (%s)", p.from(), p.To, p.Step)
	switch p.Step {
	case stepPrepared:
		if p.Downgrade {
			if v, err := readPermit(permitPath); err == nil && v == p.To {
				_ = os.Remove(permitPath)
			}
		}
		if err := p.clear(); err != nil {
			return record("failed", p.From, p.To, err)
		}
		return record("failed", p.From, p.To, errors.New("the upgrade was interrupted before anything was replaced; nothing changed"))
	case stepReplaced:
		if err := restartRuned(); err != nil {
			return a.rollback(ctx, p, err)
		}
		return a.conclude(ctx, p)
	default:
		return a.rollback(ctx, p, errors.New("the upgrade was interrupted while files were being replaced"))
	}
}

// prepare decides whether the staged upgrade may go ahead, and leaves
// everything ready to replace files: the new binaries verified in the workdir,
// the old files backed up, and the record written. A non-empty skip says why
// there is nothing to do. p.From is set even with an error.
func (a *Applier) prepare(ctx context.Context, m *Manifest, tarball string) (p *pending, skip string, err error) {
	p = &pending{To: m.Version}
	unit, err := a.readUnit()
	if err != nil {
		return p, "", err
	}
	if err := unit.Check(); err != nil {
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
		return p, "already at " + m.Version, nil
	}
	if p.Downgrade = needsPermit(m.Version, p.From); p.Downgrade {
		if err := a.checkPermit(m.Version, p.From); err != nil {
			return p, "", err
		}
	}
	if p.GRPCAddr, err = unit.grpcAddr(); err != nil {
		return p, "", err
	}

	newRune, newRuned, err := a.verifyAndUnpack(ctx, m, tarball)
	if err != nil {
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
		return p, "", err
	}
	if err := p.save(stepPrepared); err != nil {
		return p, "", err
	}
	if p.Downgrade {
		if err := os.Remove(permitPath); err != nil {
			_ = p.clear()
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
	if err := copySynced(p.newRune, p.rune(), 0o755); err != nil {
		return err
	}
	if err := copySynced(p.newRuned, p.Runed, 0o755); err != nil {
		return err
	}
	_ = os.Remove(p.newRune) // the workdir is in memory
	_ = os.Remove(p.newRuned)
	logf("installed the %s binaries in %s", p.To, filepath.Dir(p.Runed))
	if p.HasApplier {
		p.Note = refreshRunedUnit(p.unit)
	}
	if err := p.save(stepReplaced); err != nil {
		return err
	}
	return restartRuned()
}

// conclude decides the outcome of an upgrade whose files are all in place.
func (a *Applier) conclude(ctx context.Context, p *pending) error {
	// A release without an applier may not report `ready` either.
	if err := a.healthy(ctx, p.GRPCAddr, p.To, p.HasApplier, verifyBudget); err != nil {
		return a.rollback(ctx, p, err)
	}
	if err := a.updateApplier(p); err != nil {
		logf("⚠️  %v", err)
		p.Note = joinNotes(p.Note, err.Error())
	}
	_ = writeResult("success", p.From, p.To, p.Note)
	if err := p.clear(); err != nil {
		return err
	}
	_ = os.RemoveAll(backupDir())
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
		return fmt.Errorf("%s changed since it was installed, so the upgrade helper stays at its old version: %w", p.Runed, err)
	}
	if out, err := exec.Command(p.Runed, "install-upgrader", "--staging", a.StagingDir).CombinedOutput(); err != nil { // #nosec G204 -- root's own binary, digest checked above
		return fmt.Errorf("the upgrade helper stays at its old version: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *Applier) rollback(ctx context.Context, p *pending, cause error) error {
	logf("❌ %v", cause)
	logf("rolling back to %s", p.from())
	if err := p.restore(); err != nil {
		// The record stays, so the next boot tries again.
		return record("failed", p.From, p.To, fmt.Errorf("%w; rolling back failed too: %w; the old files are in %s", cause, err, backupDir()))
	}
	rerr := restartRuned()
	if !p.HasApplier {
		if err := systemctl("start", UpgradePathUnit); err != nil {
			logf("⚠️  %v", err)
		}
	}
	if rerr == nil {
		// By version only: the old release may not report `ready`.
		rerr = a.healthy(ctx, p.GRPCAddr, p.From, false, rollbackVerifyBudget)
	}
	outcome, reason := "rolled-back", cause
	if rerr != nil {
		outcome, reason = "failed", fmt.Errorf("%w; %s is back in place but didn't come up: %w; its files are also in %s", cause, p.from(), rerr, backupDir())
	}
	err := record(outcome, p.From, p.To, reason)
	if cerr := p.clear(); cerr != nil {
		logf("⚠️  %v", cerr)
	} else if rerr == nil {
		_ = os.RemoveAll(backupDir())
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

func restartRuned() error {
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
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
		return fmt.Errorf("%s, so it takes root's permission, once; run:  %s   and retry", whyPermit(target, installed), PermitCommand(target))
	}
	return nil
}

// readPermit returns the version root allows to go back to, "" if none. A
// permit that anyone else could have written is an error.
func readPermit(path string) (string, error) {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return "", nil
	}
	if err := checkRootOwned(path); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	return strings.TrimSpace(string(b)), err
}

// maxConsumeBytes caps what the applier copies into the workdir. The
// workdir is tmpfs (RAM), so this bounds both a legit apply's peak and a
// hostile service account ballooning /run before verification. Real
// server tarballs are ~40-60 MB.
const maxConsumeBytes = 256 << 20

// consume moves manifest+tarball into the workdir via validated fds and
// removes ready/manifest/tarball from the staging dir — on EVERY outcome.
// An error that left `ready` behind would make systemd refire the oneshot
// in a loop until the path unit trips its trigger limit and lands in
// failed state, after which no future upgrade ever fires; a failed consume
// must therefore still consume the trigger (the operator re-stages).
func (a *Applier) consume() (*Manifest, string, error) {
	// The staging directory itself is rune-writable, so even the unlinks
	// must not traverse it by path (a swapped-in symlink would point
	// root's unlinkat elsewhere): open it once, O_NOFOLLOW, and do
	// everything through the dirfd. Residual (availability-only): if the
	// service account replaces the whole dir with a symlink, this open
	// fails ELOOP before the unlink defers exist and `ready` survives at
	// the symlink's target — the refire is then contained by systemd's
	// trigger limit rather than consumed.
	dirfd, err := syscall.Open(a.StagingDir, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", fmt.Errorf("staging dir: %w", err)
	}
	defer syscall.Close(dirfd)
	defer unlinkStaged(dirfd)

	var dirStat syscall.Stat_t
	if err := syscall.Fstat(dirfd, &dirStat); err != nil {
		return nil, "", fmt.Errorf("staging dir: %w", err)
	}

	manifestBytes, err := consumeFileAt(dirfd, a.StagingDir, manifestName, dirStat.Uid, "")
	if err != nil {
		return nil, "", err
	}
	tarLocal := filepath.Join(workdir, tarballName)
	_ = os.Remove(tarLocal)
	if _, err := consumeFileAt(dirfd, a.StagingDir, tarballName, dirStat.Uid, tarLocal); err != nil {
		return nil, "", err
	}

	m, err := parseManifest(manifestBytes)
	if err != nil {
		return nil, "", err
	}
	return m, tarLocal, nil
}

func unlinkStaged(dirfd int) {
	for _, name := range []string{manifestName, tarballName, readyName} {
		_ = syscall.Unlinkat(dirfd, name)
	}
}

// dropStaged removes a staged upgrade without looking at it.
func (a *Applier) dropStaged() {
	dirfd, err := syscall.Open(a.StagingDir, syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer syscall.Close(dirfd)
	unlinkStaged(dirfd)
}

// consumeFileAt opens name relative to the staging dirfd with O_NOFOLLOW,
// validates the fd (regular file, owned by the staging dir's owner, link
// count 1) and either returns its bytes (dst=="") or copies the fd's
// content to dst (root-owned, O_EXCL). It never touches a staging path by
// name — the service user owns those inodes and can swap them at any
// moment; the fd is the only trustworthy handle.
func consumeFileAt(dirfd int, dir, name string, wantUID uint32, dst string) ([]byte, error) {
	fd, err := syscall.Openat(dirfd, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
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
	n, err := io.Copy(out, io.LimitReader(f, maxConsumeBytes+1))
	if err != nil {
		_ = os.Remove(dst)
		return nil, err
	}
	if n > maxConsumeBytes {
		_ = os.Remove(dst)
		// Refuse rather than truncate: a silently truncated copy would
		// die later as a misleading digest mismatch.
		return nil, fmt.Errorf("%s/%s exceeds the %dMB consume cap", dir, name, maxConsumeBytes>>20)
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

	newRune = filepath.Join(workdir, "rune.new")
	newRuned = filepath.Join(workdir, "runed.new")
	if err := untarBinaries(tarLocal, map[string]string{"rune": newRune, "runed": newRuned}); err != nil {
		return "", "", err
	}
	// The workdir is tmpfs (RAM): drop the tarball as soon as it is
	// unpacked to bound peak usage.
	_ = os.Remove(tarLocal)
	return newRune, newRuned, nil
}

// refreshRunedUnit rewrites runed.service from the new binary's template, keeping
// the live unit's user, binary and config. It leaves the unit alone, and says
// why, if that would lose something; a failed upgrade restores the backup.
func refreshRunedUnit(unit LiveUnit) (note string) {
	runedUnitPath := runedUnitPath()
	if unit.User == "" {
		return leftUnchanged("it runs runed as root, and the new one wouldn't")
	}
	// Writing here when systemd loads the unit from elsewhere would hide that
	// one instead of refreshing it.
	if liveFragmentPath() != runedUnitPath {
		return leftUnchanged("systemd loads runed.service from elsewhere")
	}
	out, err := exec.Command(unit.BinaryPath, "print-systemd", "--user", unit.User, "--group", unit.Group, // #nosec G204 -- root's own binary, just installed from verified bytes
		"--binary", unit.BinaryPath, "--config", unit.ConfigPath).Output()
	if err != nil {
		return leftUnchanged(fmt.Sprintf("the new build couldn't print its unit: %v", err))
	}
	current, err := os.ReadFile(runedUnitPath)
	if err != nil {
		return leftUnchanged(err.Error())
	}
	if string(current) == string(out) {
		return ""
	}
	if reason := unitRefreshUnsafe(string(current), string(out)); reason != "" {
		return leftUnchanged(reason)
	}
	if err := writeSynced(runedUnitPath, out, 0o644); err != nil {
		return leftUnchanged(err.Error())
	}
	logf("refreshed %s; changes:", runedUnitPath)
	journalDiff(string(current), string(out))
	return ""
}

func leftUnchanged(reason string) string {
	runedUnitPath := runedUnitPath()
	note := "left " + runedUnitPath + " unchanged: " + reason
	logf("⚠️  %s", note)
	logf("    apply any new directives by hand, or use a drop-in under %s.d/", runedUnitPath)
	return note
}

// liveFragmentPath returns the unit file systemd actually loaded runed
// from, or "" when it cannot be determined.
func liveFragmentPath() string {
	out, err := exec.Command("systemctl", "show", runedUnit, "-p", "FragmentPath", "--value").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// unitRefreshUnsafe reports why the live runed unit must not be replaced by
// a print-systemd render, or "" when the refresh is safe.
//
// The check is derived from the render rather than a hardcoded list, so it
// stays correct as the template grows: a directive the live unit sets and
// the render does not is one the refresh would silently drop. It compares
// names and ExecStart flags, not values — a hand-tuned RestartSec= is reset
// to the template's, which journalDiff records.
//
// Units written by an out-of-tree provisioner are the real case:
// EnvironmentFile= carrying credentials, or no User= because runed runs as
// root there. Dropping either while still reporting a successful upgrade is
// the worst outcome this applier can produce.
func unitRefreshUnsafe(current, rendered string) string {
	if strings.TrimSpace(current) == "" {
		return ""
	}
	cur, ren := unitDirectives(current), unitDirectives(rendered)
	var dropped []string
	for d := range cur {
		if !ren[d] && !benignDirectives[d] {
			dropped = append(dropped, d)
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		return "it sets " + strings.Join(dropped, ", ") + ", which this build's unit template cannot express"
	}
	if !cur["User"] && ren["User"] {
		return "it runs runed as root (no User=), and the refresh would change the service user"
	}
	return ""
}

// benignDirectives are inert: losing one changes nothing about how the
// service runs, so it must not disable the refresh for ever over a cosmetic
// line. examples/config/runed.service ships Documentation=. Alias= is
// deliberately absent: it creates a working second name for the unit.
var benignDirectives = map[string]bool{
	"Documentation": true,
}

// joinContinuations folds systemd's backslash line continuations into one
// logical line each. Skipping the wrapped lines instead would drop the
// flags they carry — a long ExecStart is normally written wrapped, and
// that is precisely where --data-dir lives.
func joinContinuations(unit string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(unit, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasSuffix(t, "\\") {
			cur.WriteString(strings.TrimSuffix(t, "\\"))
			cur.WriteString(" ")
			continue
		}
		if cur.Len() > 0 {
			cur.WriteString(t)
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		out = append(out, t)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// unitDirectives returns what a unit file sets: every directive name, plus
// each flag in an ExecStart command line as "ExecStart --<flag>", dashes
// normalised.
//
// The flags matter as much as the directive names. runed takes two dozen
// daemon flags and the template reproduces one of them, so a unit started with
// e.g. --data-dir would come back pointing at the default store: the server
// would restart on an empty database, pass verification, and report a
// successful upgrade.
func unitDirectives(unit string) map[string]bool {
	out := map[string]bool{}
	for _, line := range joinContinuations(unit) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		out[k] = true
		if k == "ExecStart" {
			for _, f := range strings.Fields(v) {
				if !strings.HasPrefix(f, "-") {
					continue
				}
				// "--flag=value" and "--flag value" are the same flag, and
				// Go's flag package accepts "-flag" for "--flag".
				name, _, _ := strings.Cut(f, "=")
				out["ExecStart --"+strings.TrimLeft(name, "-")] = true
			}
		}
	}
	return out
}

// waitHealthy asks the server at addr for its version until it answers with the
// one wanted ("" accepts any) and, if requireReady, says that it has finished
// starting. Then it waits and asks again, and checks that systemd didn't restart
// runed in between: a crash-looping runed answers for a few seconds each time.
func waitHealthy(ctx context.Context, addr, version string, requireReady bool, budget time.Duration) error {
	probe := func() bool {
		resp := serverVersion(ctx, addr)
		return resp != nil && (version == "" || resp.GetVersion() == version) && (!requireReady || resp.GetReady())
	}
	deadline := time.Now().Add(budget)
	for !probe() {
		if time.Now().After(deadline) {
			return fmt.Errorf("the server at %s did not answer healthy as %s within %s", addr, version, budget)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	before := nRestarts()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(verifyHoldDown):
	}
	if !probe() {
		return fmt.Errorf("the server answered as %s but did not stay up for %s", version, verifyHoldDown)
	}
	if after := nRestarts(); after != before {
		return fmt.Errorf("runed restarted within %s (NRestarts %s -> %s): crash loop", verifyHoldDown, before, after)
	}
	logf("server answering healthy as %s, stable over %s", version, verifyHoldDown)
	return nil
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

// grpcAddr is where the health check finds runed, in runed's own order: flag,
// environment, runefile.
func (u LiveUnit) grpcAddr() (string, error) {
	addr := u.GRPCAddr
	// systemctl doesn't show what an EnvironmentFile= sets; the process has it.
	if env, err := os.ReadFile(filepath.Join("/proc", u.MainPID, "environ")); addr == "" && err == nil {
		for _, kv := range strings.Split(string(env), "\x00") {
			if v, ok := strings.CutPrefix(kv, grpcAddrEnv); ok {
				addr = v
			}
		}
	}
	if addr == "" {
		path, err := u.Runefile()
		if err != nil {
			return "", err
		}
		cfg, err := config.Load(path)
		if err != nil {
			return "", fmt.Errorf("reading the gRPC address: %w", err)
		}
		addr = cfg.Server.GRPCAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("gRPC address %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

func nRestarts() string {
	out, err := exec.Command("systemctl", "show", runedUnit, "-p", "NRestarts", "--value").Output()
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(string(out))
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
	if _, err := ParseVersion(m.Version); err != nil {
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

package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
)

// Precondition reasons, carried machine-readably in the RPC error (the CLI
// picks its degrade message from the slug, and a future fleet driver can
// aggregate per-node capability without string matching).
const (
	ReasonNoSystemd    = "no-systemd"
	ReasonUnitsMissing = "units-missing"
	ReasonInProgress   = "upgrade-in-progress"
	// ReasonUnitsStopped: the units are there, but nothing watches for a
	// staged upgrade.
	ReasonUnitsStopped = "units-stopped"
	// ReasonHost: this host needs a one-time fix by root.
	ReasonHost = "host-not-ready"
	// ReasonNeedsPermit: root hasn't allowed this downgrade.
	ReasonNeedsPermit = "downgrade-needs-permit"
)

// PreconditionError is a staging refusal with a machine-readable reason.
type PreconditionError struct {
	Reason string
	Detail string
}

func (e *PreconditionError) Error() string {
	return fmt.Sprintf("reason=%s: %s", e.Reason, e.Detail)
}

// PreconditionReason marks the error for FailedPrecondition mapping at the
// RPC layer (see pkg/api/service.UpgradeStager).
func (e *PreconditionError) PreconditionReason() string { return e.Reason }

// PreconditionReason extracts the reason slug from an error string formatted
// by PreconditionError (possibly wrapped in a gRPC status message).
func PreconditionReason(msg string) string {
	i := strings.Index(msg, "reason=")
	if i < 0 {
		return ""
	}
	rest := msg[i+len("reason="):]
	if j := strings.IndexAny(rest, ": "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// Unit names and the directory the applier's systemd units are installed under.
const (
	UpgradeServiceUnit = "runed-upgrade.service"
	UpgradePathUnit    = "runed-upgrade.path"
	UpgradeResumeUnit  = "runed-upgrade-resume.service"
	runedUnit          = "runed.service"
)

// Stager stages a server upgrade as the unprivileged service user: it
// downloads and digest-checks the tarball into <data-dir>/upgrade, writes
// the manifest, and creates `ready` — which the root applier's path unit
// consumes. It never touches binaries or systemd itself.
type Stager struct {
	DataDir  string
	NodeID   string
	EventLog events.EventLog
	Logger   log.Logger
	HTTP     *http.Client

	// readUnit is replaced in tests.
	readUnit func() (LiveUnit, error)

	// mu is the in-process half of single-flight; the flock below covers
	// other processes. Both only cover stage→ready — the apply window is
	// guarded by the ready-file/applier-active preconditions instead,
	// because applying restarts this process and releases everything.
	mu sync.Mutex
}

// Stage validates preconditions and stages version. sha256 is the digest
// the CLI resolved from checksums.txt; the stager enforces it so obviously
// bad bytes fail minutes earlier than the applier's own independent
// re-verification would catch them.
//
// A refusal or failure is recorded as an event as well as returned, so the
// server's own record shows who tried what, not only the caller's terminal.
func (s *Stager) Stage(ctx context.Context, version, sha256, requester string) error {
	recorded := false
	err := s.stage(ctx, version, sha256, requester, &recorded)
	if err != nil && !recorded {
		_ = s.refused(requester, version, err)
	}
	return err
}

// refused records that a request wasn't staged.
func (s *Stager) refused(requester, version string, why error) error {
	v := version
	if len(v) > 80 {
		v = v[:80] + "..."
	}
	msg := fmt.Sprintf("Server upgrade requested by %s to %s wasn't staged: %v", requester, v, why)
	if len(msg) > 512 { // the error may quote whatever version was sent
		msg = msg[:512] + "..."
	}
	return s.emitLevel(types.EventLevelWarn, "UpgradeNotStaged", SanitizeServerDetail(msg))
}

// request is what the stager is staging, kept on disk while it does, so that
// a runed that stops meanwhile reports it at its next start: the refusal it
// would have recorded may not have made it into the events.
type request struct {
	Version   string `json:"version"`
	Requester string `json:"requester"`
}

func requestPath(dataDir string) string { return filepath.Join(dataDir, "upgrade-request.json") }

// errInterrupted is what a staging that runed didn't finish is recorded with.
var errInterrupted = errors.New("runed restarted while staging it, so nothing changed")

// RecordInterrupted records a staging that the last runed began and didn't
// finish. It runs at startup, before anything can stage.
func (s *Stager) RecordInterrupted() {
	b, err := os.ReadFile(requestPath(s.DataDir))
	if err != nil {
		return
	}
	var r request
	if json.Unmarshal(b, &r) == nil && r.Version != "" {
		if _, err := os.Lstat(ReadyPath(s.DataDir)); err == nil {
			_ = os.Remove(requestPath(s.DataDir)) // it was staged; the applier reports the rest
			return
		}
		if s.refused(r.Requester, r.Version, errInterrupted) != nil {
			return // next time
		}
		_ = os.RemoveAll(StagingDir(s.DataDir))
	}
	_ = os.Remove(requestPath(s.DataDir))
}

func (s *Stager) stage(ctx context.Context, version, sha256, requester string, recorded *bool) (err error) {
	if err := s.checkRequest(version, sha256); err != nil {
		return err
	}

	// TryLock, not Lock: a second concurrent call must get a prompt
	// upgrade-in-progress, not queue behind a multi-minute download.
	if !s.mu.TryLock() {
		return &PreconditionError{Reason: ReasonInProgress, Detail: "another upgrade is staging"}
	}
	defer s.mu.Unlock()

	staging := StagingDir(s.DataDir)
	if err := os.MkdirAll(filepath.Dir(staging), 0o755); err != nil {
		return err
	}
	lock, err := acquireFlock(filepath.Join(filepath.Dir(staging), ".upgrade.lock"))
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return &PreconditionError{Reason: ReasonInProgress, Detail: "another upgrade is staging"}
		}
		return fmt.Errorf("acquiring upgrade lock: %w", err)
	}
	defer lock.release()

	if v, ok := s.inFlight(staging); ok {
		return &PreconditionError{Reason: ReasonInProgress, Detail: fmt.Sprintf("upgrade to %s is already in progress", v)}
	}

	rb, err := json.Marshal(request{Version: version, Requester: requester})
	if err != nil {
		return err
	}
	if err := os.WriteFile(requestPath(s.DataDir), rb, 0o600); err != nil {
		return err
	}
	defer func() {
		// Kept if the outcome couldn't be recorded, for the next start to.
		if err != nil {
			*recorded = true
			if s.refused(requester, version, err) != nil {
				return
			}
		}
		_ = os.Remove(requestPath(s.DataDir))
	}()
	return s.stageLocked(ctx, staging, version, sha256, requester)
}

// stageLocked stages version while holding the lock.
func (s *Stager) stageLocked(ctx context.Context, staging, version, sha256, requester string) error {
	if err := s.checkHost(version); err != nil {
		return err
	}

	// Fresh staging dir per attempt: a partial tarball from a killed
	// earlier attempt must not confuse this one.
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}

	asset := ServerAsset(runtime.GOARCH)
	url := DownloadURL(version, asset)
	s.Logger.Info("Staging server upgrade", log.Str("version", version), log.Str("url", url))

	resp, err := fetchWithRetry(ctx, s.httpClient(), url)
	if err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	defer resp.Body.Close()

	err = s.checkDisk(staging, resp.ContentLength)
	if err == nil {
		// The applier needs room for the tarball, what is in it (two and a half
		// times that), and as much again for the backups.
		err = s.checkDisk(filepath.Dir(stateDir), 6*resp.ContentLength)
	}
	if err != nil {
		_ = os.RemoveAll(staging)
		return err
	}

	tarPath := filepath.Join(staging, tarballName)
	got, err := downloadTo(tarPath, resp.Body)
	if err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("downloading %s: %w", asset, err)
	}
	if err := VerifyDigest(got, sha256); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("%s: %w", asset, err)
	}

	m := Manifest{Version: version, StagedAt: time.Now().UTC()}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, manifestName), mb, 0o644); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}

	s.emit("UpgradeStaged", fmt.Sprintf("Server upgrade to %s staged by %s; applying now (the server will restart)", version, requester))

	// `ready` last: it is the trigger. Created synchronously — the reply
	// racing the restart is handled client-side (a transport error on
	// UpgradeServer means "possibly staged, poll anyway").
	if err := os.WriteFile(ReadyPath(s.DataDir), []byte(version+"\n"), 0o644); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("creating ready trigger: %w", err)
	}
	return nil
}

// checkRequest refuses what can never work on this host.
func (s *Stager) checkRequest(version, sha256 string) error {
	if err := CheckTarget(version); err != nil {
		return fmt.Errorf("invalid target version: %w", err)
	}
	if runtime.GOOS != "linux" {
		return &PreconditionError{Reason: ReasonNoSystemd, Detail: "server self-upgrade requires a linux systemd deployment"}
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return &PreconditionError{Reason: ReasonNoSystemd, Detail: "this server isn't running under systemd"}
	}
	if len(sha256) != 64 {
		return fmt.Errorf("sha256 must be a 64-char hex digest")
	}
	return s.checkUnits()
}

// checkUnits verifies the applier units are installed and that the path
// unit watches THIS server's staging dir. A runefile whose data_dir moved
// after install would otherwise stage into a directory nothing watches — a
// silent wedge.
func (s *Stager) checkUnits() error {
	pathUnit := filepath.Join(unitDir, UpgradePathUnit)
	b, err := os.ReadFile(pathUnit)
	if err != nil {
		return &PreconditionError{Reason: ReasonUnitsMissing, Detail: fmt.Sprintf("%s not installed", pathUnit)}
	}
	for _, unit := range []string{UpgradeServiceUnit, UpgradeResumeUnit} {
		if _, err := os.Stat(filepath.Join(unitDir, unit)); err != nil {
			return &PreconditionError{Reason: ReasonUnitsMissing, Detail: fmt.Sprintf("%s not installed", filepath.Join(unitDir, unit))}
		}
	}
	want := ReadyPath(s.DataDir)
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "PathExists="); ok {
			if strings.TrimSpace(v) == want {
				return nil
			}
			return &PreconditionError{Reason: ReasonUnitsMissing,
				Detail: fmt.Sprintf("%s watches %s, but this server stages to %s — reinstall the units", pathUnit, strings.TrimSpace(v), want)}
		}
	}
	return &PreconditionError{Reason: ReasonUnitsMissing, Detail: fmt.Sprintf("%s has no PathExists=", pathUnit)}
}

// checkHost refuses what the applier would refuse too, before a long download
// that nothing would apply. The applier checks it all again: nothing that this
// process says counts there.
func (s *Stager) checkHost(target string) error {
	state, err := unitState(UpgradePathUnit)
	if err != nil {
		// Not "stopped": it may well be running, and the cause is what to fix.
		return &PreconditionError{Reason: ReasonHost, Detail: fmt.Sprintf("can't ask systemd whether %s runs: %v", UpgradePathUnit, err)}
	}
	if state != "active" {
		return &PreconditionError{Reason: ReasonUnitsStopped, Detail: fmt.Sprintf("%s is %s, so nothing would apply the upgrade", UpgradePathUnit, state)}
	}
	read := s.readUnit
	if read == nil {
		read = readLiveUnit
	}
	unit, err := read()
	if err != nil {
		return err
	}
	if err := unit.Check(); err != nil {
		return &PreconditionError{Reason: ReasonHost, Detail: err.Error()}
	}
	installed, _ := InstalledVersion(unit.BinaryPath) // "" takes a permit
	if installed == target {
		return &PreconditionError{Reason: ReasonHost, Detail: alreadyInstalled(target)}
	}
	if !needsPermit(target, installed) {
		return nil
	}
	permit, err := readPermit(permitPath)
	if permit == target || os.IsPermission(err) {
		return nil // one that can't be read from here is for the applier to judge
	}
	if err != nil {
		return &PreconditionError{Reason: ReasonHost, Detail: err.Error()}
	}
	return &PreconditionError{Reason: ReasonNeedsPermit, Detail: whyPermit(target, installed)}
}

// unitState is the unit's ActiveState, or why systemd didn't say (no D-Bus,
// for one). A variable only for tests.
var unitState = func(unit string) (string, error) {
	// An unprivileged read. Not is-active, which calls a running oneshot
	// ("activating") not active.
	var stderr strings.Builder
	cmd := exec.Command("systemctl", "show", "-p", "ActiveState", "--value", unit) // #nosec G204 -- unit is a constant
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	state := strings.TrimSpace(string(out))
	if err == nil && state != "" {
		return state, nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return "", fmt.Errorf("systemctl show %s: %s", unit, firstLine(msg))
	}
	if err == nil {
		err = errors.New("no ActiveState")
	}
	return "", fmt.Errorf("systemctl show %s: %w", unit, err)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// inFlight reports an upgrade currently staged or applying.
func (s *Stager) inFlight(staging string) (string, bool) {
	ready := filepath.Join(staging, readyName)
	if fi, err := os.Lstat(ready); err == nil && fi.Mode().IsRegular() {
		b, _ := os.ReadFile(ready)
		// A trigger older than the applier's staleness window is one the
		// applier would consume as a no-op, so it must not block a new
		// attempt for ever. Re-staging overwrites it.
		if mb, err := os.ReadFile(filepath.Join(staging, manifestName)); err == nil {
			if m, err := parseManifestVersion(mb); err == nil && m.Stale(time.Now()) {
				return "", false
			}
		}
		return strings.TrimSpace(string(b)), true
	}
	// This is what guards the apply window. The flock can't, because the
	// applier restarts its holder.
	for _, unit := range []string{UpgradeServiceUnit, UpgradeResumeUnit} {
		if state, _ := unitState(unit); state == "active" || state == "activating" {
			return "(applying)", true
		}
	}
	return "", false
}

func (s *Stager) checkDisk(dir string, contentLength int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil || st.Bsize <= 0 {
		return nil // unknown filesystems don't block the upgrade
	}
	free := st.Bavail * uint64(st.Bsize) // #nosec G115 -- Bsize > 0 checked above
	need := uint64(128 << 20)
	if contentLength > 0 {
		need = uint64(contentLength)
	}
	need += 64 << 20 // margin: the staging dir shares a filesystem with the store
	if free < need {
		return fmt.Errorf("not enough free space in %s: need ~%dMB, have %dMB", dir, need>>20, free>>20)
	}
	return nil
}

func (s *Stager) httpClient() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (s *Stager) emit(reason, message string) {
	_ = s.emitLevel(types.EventLevelInfo, reason, message)
}

func (s *Stager) emitLevel(level types.EventLevel, reason, message string) error {
	if s.EventLog == nil {
		return nil
	}
	now := time.Now().UTC()
	return s.EventLog.Emit(context.Background(), types.Event{
		Kind:      "Node",
		Name:      s.NodeID,
		Level:     level,
		Reason:    reason,
		Message:   message,
		FirstSeen: now,
		LastSeen:  now,
		Count:     1,
	})
}

func downloadTo(path string, r io.Reader) (sha string, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	limited := io.LimitReader(r, maxArtifactBytes+1)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), limited)
	if err != nil {
		return "", err
	}
	if n > maxArtifactBytes {
		return "", fmt.Errorf("artifact exceeds %dMB cap", maxArtifactBytes>>20)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type flock struct{ f *os.File }

func acquireFlock(path string) (*flock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("flock: %w", err)
	}
	return &flock{f: f}, nil
}

func (l *flock) release() {
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

// SanitizeServerDetail strips control bytes from a server-supplied string
// before it is printed. The channel has no transport authentication, so a
// detail can carry ANSI escapes that reposition or overwrite the lines
// around it — including a command the operator is being told to run.
func SanitizeServerDetail(s string) string {
	return strings.Map(func(r rune) rune {
		// C0, DEL and the 8-bit C1 block (U+009B decodes to CSI on
		// terminals that honour it), plus Unicode format characters,
		// which can reorder what is displayed relative to what is copied.
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// parseManifestVersion decodes just enough of a staged manifest to judge
// its age. The applier has its own stricter parse; this one only has to
// answer "is this trigger stale".
func parseManifestVersion(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

//go:build linux

package upgrade

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
)

const (
	older  = "v0.0.1-dev.149"
	before = "v0.0.1-dev.150"
	after  = "v0.0.1-dev.151"
)

// A host in a temporary directory, with a runed of the version `before`.
type host struct {
	*Applier
	dir       string
	systemctl []string // what was asked of systemd
	unhealthy string   // the version whose health check fails
}

func newHost(t *testing.T) *host {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := &host{dir: dir}
	setVar(t, &trustedBase, dir)
	setVar(t, &trustedUID, uint32(os.Getuid()))
	setVar(t, &resultDir, filepath.Join(dir, "run"))
	setVar(t, &stateDir, filepath.Join(dir, "state"))
	setVar(t, &unitDir, filepath.Join(dir, "units"))
	setVar(t, &permitPath, filepath.Join(dir, "etc", "allow-downgrade"))
	setVar(t, &ApplierPath, filepath.Join(dir, "lib", "apply-upgrade"))
	setVar(t, &systemctl, func(args ...string) error {
		h.systemctl = append(h.systemctl, strings.Join(args, " "))
		return nil
	})
	setVar(t, &runsInstalled, func(string) bool { return false })
	setVar(t, &hostStopping, func() bool { return false })
	for _, d := range []string{"bin", "etc", "lib", "units", "data/upgrade"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	buildWithVersion(t, h.path("bin/runed"), before)
	h.write(t, "bin/rune", "rune "+before)
	h.write(t, "lib/apply-upgrade", "applier "+before)
	h.write(t, "etc/runefile.toml", "[server]\ngrpc_address = \"0.0.0.0:7999\"\n")
	for _, u := range []string{runedUnit, UpgradePathUnit, UpgradeServiceUnit, UpgradeResumeUnit} {
		h.write(t, "units/"+u, "unit "+before)
	}

	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h.Applier = NewApplier(h.path("data/upgrade"))
	h.readUnit = func() (LiveUnit, error) {
		u := LiveUnit{Ambient: "cap_net_bind_service"}
		u.User, u.Group, u.BinaryPath, u.ConfigPath = "rune", "rune", h.path("bin/runed"), h.path("etc/runefile.toml")
		return u, nil
	}
	h.serviceUID = func() (uint32, error) { return uint32(os.Getuid()), nil }
	h.healthy = func(_ context.Context, address func() (string, error), version string, _ bool, _, _ time.Duration) error {
		if addr, _ := address(); addr != "127.0.0.1:7999" {
			t.Errorf("health check asked %q", addr)
		}
		if version == h.unhealthy {
			return errors.New("did not come up")
		}
		return nil
	}
	return h
}

func (h *host) path(p string) string { return filepath.Join(h.dir, p) }

func (h *host) write(t *testing.T, p, text string) {
	t.Helper()
	if err := os.WriteFile(h.path(p), []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

// stage puts a release in the staging dir, as runed does, and publishes its
// checksum. Its runed is a script that notes how it was called.
func (h *host) stage(t *testing.T, version string, hasApplier bool) {
	t.Helper()
	runed := "#!/bin/sh\n# runed " + version + "\n" +
		"[ \"$1\" = -version ] && { echo 'Rune " + version + " (test) - now linux/test'; exit 0; }\n" +
		"echo \"$@\" >> " + h.path("calls") + "\n"
	if hasApplier {
		runed += "# " + string(applierMarker) + "\n"
	}
	h.stageRuned(t, version, runed)
}

func (h *host) stageRuned(t *testing.T, version, runed string) {
	t.Helper()
	tarball := filepath.Join(h.StagingDir, tarballName)
	f, err := os.Create(tarball)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, text := range map[string]string{"rune": "rune " + version, "runed": runed} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(text))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []interface{ Close() error }{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := SHA256File(tarball)
	if err != nil {
		t.Fatal(err)
	}
	h.fetchSums = func(context.Context, string) (Checksums, error) {
		return ParseChecksums(strings.NewReader(digest + "  dist/" + ServerAsset(runtime.GOARCH) + "\n"))
	}
	m, err := json.Marshal(Manifest{Version: version, StagedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	h.write(t, "data/upgrade/"+manifestName, string(m))
	h.write(t, "data/upgrade/"+readyName, version)
}

// version says which release's files are installed, and fails if they're mixed.
func (h *host) version(t *testing.T) string {
	t.Helper()
	rune_, err := os.ReadFile(h.path("bin/rune"))
	if err != nil {
		t.Fatal(err)
	}
	v := strings.TrimPrefix(string(rune_), "rune ")
	if got, err := InstalledVersion(h.path("bin/runed")); err == nil {
		if got != v {
			t.Fatalf("rune is %s but runed is %s", v, got)
		}
		return v
	}
	if b, _ := os.ReadFile(h.path("bin/runed")); !strings.Contains(string(b), "# runed "+v+"\n") {
		t.Fatalf("rune is %s but runed isn't", v)
	}
	return v
}

func (h *host) exists(p string) bool {
	_, err := os.Lstat(h.path(p))
	return err == nil
}

// done checks the outcome, and that nothing is left to resume or start again.
func (h *host) done(t *testing.T, outcome, version string) *Result {
	t.Helper()
	r, _, err := ReadResult()
	if err != nil {
		t.Fatal(err)
	}
	if r.Outcome != outcome {
		t.Errorf("outcome %q (%s), want %q", r.Outcome, r.Reason, outcome)
	}
	if v := h.version(t); v != version {
		t.Errorf("installed is %s, want %s", v, version)
	}
	for _, p := range []string{"state/pending.json", "data/upgrade/" + readyName, "data/upgrade/" + tarballName} {
		if h.exists(p) {
			t.Errorf("%s is still there", p)
		}
	}
	return r
}

func TestApply(t *testing.T) {
	h := newHost(t)
	must(t, os.WriteFile(h.path("state/unfinished"), nil, 0o600)) // left by upgrade-server.sh
	h.stage(t, after, true)
	if err := h.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.done(t, "success", after)
	if !slices.Contains(h.systemctl, "restart "+runedUnit) {
		t.Error("runed wasn't restarted")
	}
	calls, _ := os.ReadFile(h.path("calls"))
	if !strings.Contains(string(calls), "install-upgrader") {
		t.Errorf("the applier wasn't updated; calls: %s", calls)
	}
	if h.exists("state/backup") || h.exists("state/work") || h.exists("state/unfinished") {
		t.Error("files are left over")
	}
}

// A power cut brings back what was removed from a directory after its last sync,
// and empties /run, where the result is.
func TestApply_PowerCutAfterTheOutcome(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	onDisk, sync := "", syncDir
	setVar(t, &syncDir, func(dir string) error {
		if dir == stateDir {
			onDisk = filepath.Join(t.TempDir(), "state")
			must(t, os.CopyFS(onDisk, os.DirFS(stateDir)))
			if h.exists("state/work") && !h.exists("state/pending.json") {
				t.Error("a power cut now would say that nothing was replaced")
			}
		}
		return sync(dir)
	})
	must(t, h.Apply(t.Context()))
	h.done(t, "success", after)
	stateLock.Close()

	must(t, os.RemoveAll(stateDir))
	must(t, os.Rename(onDisk, stateDir))
	must(t, os.RemoveAll(resultDir))
	for _, p := range []string{"state/pending.json", "state/work", "state/backup"} {
		if h.exists(p) {
			t.Errorf("%s is back", p)
		}
	}
	must(t, h.Resume(t.Context()))
	if r, _, err := ReadResult(); err == nil {
		t.Errorf("a finished upgrade is reported as %q: %s", r.Outcome, r.Reason)
	}
}

// Otherwise runed, restarted by this upgrade, reports the last one's outcome.
func TestApply_ForgetsTheLastResult(t *testing.T) {
	h := newHost(t)
	if err := writeResult("failed", before, after, "the last one"); err != nil {
		t.Fatal(err)
	}
	h.stage(t, after, true)
	seen := false
	h.healthy = func(context.Context, func() (string, error), string, bool, time.Duration, time.Duration) error {
		_, _, err := ReadResult()
		seen = err == nil
		return nil
	}
	if err := h.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if seen {
		t.Error("the old result was there when the new runed started")
	}
}

// systemd starts a resume after every failure, and runed may not have read the
// result yet.
func TestResume_KeepsTheResult(t *testing.T) {
	h := newHost(t)
	h.stage(t, "v0.0.1-dev.1", true) // needs a permit
	if err := h.Apply(t.Context()); err == nil {
		t.Fatal("want an error")
	}
	stateLock.Close()
	if err := h.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, _, err := ReadResult(); err != nil || r.Outcome != "failed" {
		t.Errorf("got %+v, %v", r, err)
	}
}

// A rollback that is cut short is continued, even if the new runed, still in
// place, happens to look healthy by then.
func TestResume_FinishesARollback(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	h.unhealthy = after
	died := errors.New("power cut")
	setVar(t, &systemctl, func(args ...string) error {
		if args[0] == "restart" && h.exists("state/pending.json") {
			b, _ := os.ReadFile(h.path("state/pending.json"))
			if h.version(t) == before && strings.Contains(string(b), stepReplacing) {
				panic(died) // after the files are back, before runed restarts
			}
		}
		return nil
	})
	func() {
		defer func() {
			if r := recover(); r != died {
				t.Fatalf("got %v", r)
			}
		}()
		_ = h.Apply(t.Context())
	}()
	stateLock.Close()
	// Only half of the files made it to the disk.
	h.write(t, "bin/runed", "#!/bin/sh\n# runed "+after+"\n")
	h.unhealthy = ""
	setVar(t, &systemctl, func(...string) error { return nil })
	if err := h.Resume(t.Context()); err == nil || err.Error() != "did not come up" {
		t.Errorf("want the reason for the rollback, got %v", err)
	}
	h.done(t, "rolled-back", before)
}

func TestApply_LeavesNoBackupIfNothingWasReplaced(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	if err := os.MkdirAll(h.path("state/.pending.json.new/x"), 0o755); err != nil { // the record can't be written
		t.Fatal(err)
	}
	if err := h.Apply(t.Context()); err == nil {
		t.Fatal("want an error")
	}
	if h.exists("state/backup") {
		t.Error("the backups are still there")
	}
	h.done(t, "failed", before)
}

// A setting that was changed without a restart takes effect with the upgrade's.
func TestApply_FindsRunedAfterItMoved(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	setVar(t, &systemctl, func(args ...string) error {
		if args[0] == "restart" {
			h.write(t, "etc/runefile.toml", "[server]\ngrpc_address = \":8001\"\n")
		}
		return nil
	})
	h.healthy = func(_ context.Context, address func() (string, error), _ string, _ bool, _, _ time.Duration) error {
		if addr, err := address(); addr != "127.0.0.1:8001" {
			t.Errorf("asks %q, %v", addr, err)
		}
		return nil
	}
	if err := h.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// The service user chooses the data directory, so it may name one of root's.
func TestDropStaged_OnlyInTheServiceUsersDirectory(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	h.serviceUID = func() (uint32, error) { return uint32(os.Getuid()) + 1, nil }
	h.dropStaged()
	if err := h.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "owned by uid") {
		t.Errorf("got %v", err)
	}
	if !h.exists("data/upgrade/"+readyName) || !h.exists("data/upgrade/"+manifestName) {
		t.Error("removed files from a directory that isn't the service user's")
	}
}

// The service user can put anything in the staging directory. None of it may
// hang the applier or leave something that starts it again.
func TestApply_HostileStaging(t *testing.T) {
	for name, plant := range map[string]func(path string) error{
		"a named pipe": func(p string) error { return syscall.Mkfifo(p, 0o644) },
		"a directory":  func(p string) error { return os.MkdirAll(filepath.Join(p, "x"), 0o755) },
		"a symlink":    func(p string) error { return os.Symlink("/etc/passwd", p) },
	} {
		for _, file := range []string{readyName, manifestName, tarballName} {
			t.Run(name+" as "+file, func(t *testing.T) {
				h := newHost(t)
				h.stage(t, after, true)
				p := filepath.Join(h.StagingDir, file)
				must(t, os.Remove(p))
				must(t, plant(p))
				done := make(chan struct{})
				go func() { defer close(done); _ = h.Apply(context.Background()) }()
				select {
				case <-done:
				case <-time.After(20 * time.Second):
					t.Fatal("the applier hangs")
				}
				for _, f := range []string{readyName, manifestName, tarballName} {
					if h.exists("data/upgrade/" + f) {
						t.Errorf("%s is still there", f)
					}
				}
			})
		}
	}
}

func TestApply_RollsBackAnUnhealthyRelease(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	h.unhealthy = after
	if h.Apply(t.Context()) == nil {
		t.Fatal("want an error")
	}
	h.done(t, "rolled-back", before)
	if b, _ := os.ReadFile(ApplierPath); string(b) != "applier "+before {
		t.Error("a bad release replaced the applier")
	}
}

func TestApply_KeepsBackupsIfTheOldReleaseIsDownToo(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	h.healthy = func(context.Context, func() (string, error), string, bool, time.Duration, time.Duration) error {
		return errors.New("down")
	}
	if h.Apply(t.Context()) == nil {
		t.Fatal("want an error")
	}
	if r := h.done(t, "failed", before); !strings.Contains(r.Reason, backupDir()) {
		t.Errorf("the reason doesn't say where the old files are: %s", r.Reason)
	}
	if !h.exists("state/backup/runed") {
		t.Error("the backups are gone")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustFail(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error")
	}
}

// hasApplier checks that the parts `rune upgrade` needs are all there, or all gone.
func (h *host) hasApplier(t *testing.T, want bool) {
	t.Helper()
	for _, p := range []string{"units/" + UpgradePathUnit, "units/" + UpgradeServiceUnit, "units/" + UpgradeResumeUnit, "lib/apply-upgrade"} {
		if h.exists(p) != want {
			t.Errorf("%s exists: %v", p, !want)
		}
	}
}

// refuses applies what is staged, and checks that nothing but the result changed.
func (h *host) refuses(t *testing.T, want string) {
	t.Helper()
	runed, _ := SHA256File(h.path("bin/runed"))
	err := h.Apply(t.Context())
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	if r, _, err := ReadResult(); err != nil || r.Outcome != "failed" {
		t.Errorf("result: %+v, %v", r, err)
	}
	if now, _ := SHA256File(h.path("bin/runed")); now != runed || len(h.systemctl) > 0 {
		t.Errorf("the host was changed: %v", h.systemctl)
	}
	if h.exists("data/upgrade/"+readyName) || h.exists("state/pending.json") {
		t.Error("something is left that would start again")
	}
}

// Each refusal must leave the host alone and use the staged upgrade up, or
// systemd starts the applier again and again.
func TestApply_Refuses(t *testing.T) {
	for name, c := range map[string]struct {
		target string
		break_ func(t *testing.T, h *host)
		want   string
	}{
		"an installer that holds the lock": {after, func(t *testing.T, h *host) {
			setVar(t, &lockPatience, 20*time.Millisecond)
			must(t, os.MkdirAll(stateDir, 0o700))
			f, err := os.OpenFile(filepath.Join(stateDir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
			must(t, err)
			t.Cleanup(func() { f.Close() })
			must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
		}, "another upgrade, or an installer such as upgrade-server.sh, is working on this host"},
		"a runed that can't run here": {after, func(t *testing.T, h *host) {
			h.stageRuned(t, after, "\x7fELF built for another machine "+string(applierMarker))
		}, "the new runed doesn't run here"},
		"a runed that says it's another version": {after, func(t *testing.T, h *host) {
			h.stageRuned(t, after, "#!/bin/sh\necho 'Rune "+before+" (test)'\n# "+string(applierMarker)+"\n")
		}, "the new runed doesn't say it is " + after},
		"a tarball that isn't the release's": {after, func(t *testing.T, h *host) {
			f, err := os.OpenFile(filepath.Join(h.StagingDir, tarballName), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteString("x"); err != nil {
				t.Fatal(err)
			}
		}, "staged tarball"},
		"a downgrade without a permit": {older, nil, "echo " + older + " | sudo tee "},
		"a permit for another version": {older, func(t *testing.T, h *host) {
			h.write(t, "etc/allow-downgrade", before)
		}, "echo " + older + " | sudo tee "},
		"a permit older than an hour": {older, func(t *testing.T, h *host) {
			h.write(t, "etc/allow-downgrade", older)
			old := time.Now().Add(-PermitLifetime - time.Minute)
			must(t, os.Chtimes(h.path("etc/allow-downgrade"), old, old))
		}, "isn't from the last hour, so it takes root's permission, once; run:  echo " + older + " | sudo tee "},
		"a permit written in the future": {older, func(t *testing.T, h *host) {
			h.write(t, "etc/allow-downgrade", older)
			later := time.Now().Add(time.Hour)
			must(t, os.Chtimes(h.path("etc/allow-downgrade"), later, later))
		}, "isn't from the last hour, so it takes root's permission, once; run:  echo " + older + " | sudo tee "},
		"a permit that others can write": {older, func(t *testing.T, h *host) {
			h.write(t, "etc/allow-downgrade", older)
			must(t, os.Chmod(h.path("etc/allow-downgrade"), 0o666))
		}, "writable by root only"},
		"an installed build without a version": {after, func(t *testing.T, h *host) {
			buildWithVersion(t, h.path("bin/runed"), "")
			h.write(t, "bin/rune", "rune ?")
		}, "sudo tee"},
		"a binary that others can replace": {after, func(t *testing.T, h *host) {
			must(t, os.Chmod(h.path("bin"), 0o777))
		}, "chmod go-w"},
		"a unit without its capabilities": {after, func(_ *testing.T, h *host) {
			read := h.readUnit
			h.readUnit = func() (LiveUnit, error) { u, err := read(); u.Ambient = ""; return u, err }
		}, "AmbientCapabilities"},
		"a host without a runefile": {after, func(t *testing.T, h *host) {
			must(t, os.Remove(h.path("etc/runefile.toml")))
		}, "runefile"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.stage(t, c.target, true)
			if c.break_ != nil {
				c.break_(t, h)
			}
			h.refuses(t, c.want)
		})
	}
}

func TestApply_NothingToDo(t *testing.T) {
	h := newHost(t)
	h.stage(t, before, true)
	if err := h.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.done(t, "noop", before)
}

func TestApply_PermitWorksOnce(t *testing.T) {
	h := newHost(t)
	h.write(t, "etc/allow-downgrade", older+"\n")
	h.stage(t, older, true)
	if err := h.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.done(t, "success", older)
	stateLock.Close()                                // as when the process ends
	buildWithVersion(t, h.path("bin/runed"), before) // newer again
	h.write(t, "bin/rune", "rune "+before)
	h.stage(t, older, true)
	if err := h.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "sudo tee") {
		t.Errorf("the permit worked twice: %v", err)
	}
}

func TestApply_ToAReleaseWithoutAnApplier(t *testing.T) {
	stop, start := "stop "+UpgradePathUnit, "start "+UpgradePathUnit

	t.Run("healthy", func(t *testing.T) {
		h := newHost(t)
		h.write(t, "etc/allow-downgrade", older)
		h.stage(t, older, false)
		must(t, h.Apply(t.Context()))
		h.done(t, "success", older)
		h.hasApplier(t, false)
		if s, r := slices.Index(h.systemctl, stop), slices.Index(h.systemctl, "restart "+runedUnit); s < 0 || s > r {
			t.Errorf("the path unit must stop before the old release starts: %v", h.systemctl)
		}
		if b, err := os.ReadFile(h.path("calls")); err == nil {
			t.Errorf("a release without an applier was run by root: %s", b)
		}
	})
	t.Run("unhealthy", func(t *testing.T) {
		h := newHost(t)
		h.write(t, "etc/allow-downgrade", older)
		h.stage(t, older, false)
		h.unhealthy = older
		mustFail(t, h.Apply(t.Context()))
		h.done(t, "rolled-back", before)
		h.hasApplier(t, true)
		if !slices.Contains(h.systemctl, start) {
			t.Errorf("the path unit wasn't started again: %v", h.systemctl)
		}
	})
}

// systemd cancels the restart then, which says nothing about the release.
func TestApply_WhileTheHostShutsDown(t *testing.T) {
	h := newHost(t)
	h.stage(t, after, true)
	works := systemctl
	systemctl = func(args ...string) error {
		if args[0] == "restart" {
			return errors.New("Job for runed.service canceled.")
		}
		return works(args...)
	}
	hostStopping = func() bool { return true }
	mustFail(t, h.Apply(t.Context()))
	stateLock.Close()
	if v := h.version(t); v != after || h.exists("run/"+resultName) {
		t.Errorf("gave up on a release that was never started; installed is %s", v)
	}
	systemctl, hostStopping = works, func() bool { return false }
	must(t, h.Resume(t.Context()))
	h.done(t, "success", after)
}

// TestResume cuts an upgrade short at each step, as a reboot would.
func TestResume(t *testing.T) {
	// prepared returns a host where everything is ready for replacing files.
	prepared := func(t *testing.T) (*host, *pending) {
		h := newHost(t)
		h.write(t, "etc/allow-downgrade", older)
		h.stage(t, older, true)
		if _, err := h.begin(false); err != nil {
			t.Fatal(err)
		}
		m, tarball, err := h.consume()
		if err != nil {
			t.Fatal(err)
		}
		p, skip, err := h.prepare(t.Context(), m, tarball)
		if err != nil || skip != "" {
			t.Fatal(skip, err)
		}
		stateLock.Close() // as when the process dies
		return h, p
	}

	t.Run("nothing replaced", func(t *testing.T) {
		h, _ := prepared(t)
		h.write(t, "etc/allow-downgrade", older) // cut short before it was used up
		must(t, h.Resume(t.Context()))           // nothing failed in this run
		if r := h.done(t, "failed", before); !strings.Contains(r.Reason, "nothing changed") {
			t.Error(r.Reason)
		}
		if h.exists("etc/allow-downgrade") {
			t.Error("the permit would work a second time")
		}
	})
	t.Run("half replaced", func(t *testing.T) {
		h, p := prepared(t)
		must(t, p.save(stepReplacing))
		h.write(t, "bin/rune", "rune "+older)
		h.write(t, "units/"+runedUnit, "unit "+older)
		mustFail(t, h.Resume(t.Context()))
		h.done(t, "rolled-back", before)
		if b, _ := os.ReadFile(runedUnitPath()); string(b) != "unit "+before {
			t.Errorf("the unit wasn't put back: %s", b)
		}
	})
	t.Run("replaced and healthy", func(t *testing.T) {
		h, p := prepared(t)
		must(t, h.replace(p))
		must(t, h.Resume(t.Context()))
		h.done(t, "success", older)
	})
	t.Run("replaced, and runed runs it since the boot", func(t *testing.T) {
		h, p := prepared(t)
		must(t, h.replace(p))
		h.systemctl = nil
		runsInstalled = func(string) bool { return true }
		must(t, h.Resume(t.Context()))
		h.done(t, "success", older)
		if slices.Contains(h.systemctl, "restart "+runedUnit) {
			t.Error("runed was restarted")
		}
	})
	t.Run("replaced and unhealthy", func(t *testing.T) {
		h, p := prepared(t)
		must(t, h.replace(p))
		h.unhealthy = older
		mustFail(t, h.Resume(t.Context()))
		h.done(t, "rolled-back", before)
	})
	t.Run("a staged upgrade waits for the unfinished one", func(t *testing.T) {
		h, p := prepared(t)
		must(t, h.replace(p))
		h.stage(t, after, true)
		must(t, h.Apply(t.Context()))
		h.done(t, "success", older)
	})
	t.Run("killed before there was a record", func(t *testing.T) {
		h := newHost(t)
		h.stage(t, after, true)
		_, err := h.begin(false)
		must(t, err)
		stateLock.Close()
		must(t, h.Resume(t.Context())) // still staged, so it starts again
		stateLock.Close()
		if h.exists("run/" + resultName) {
			t.Error("a result before the upgrade has run")
		}

		_, err = h.begin(false)
		must(t, err)
		_, _, err = h.consume()
		must(t, err)
		stateLock.Close()
		must(t, h.Resume(t.Context()))
		if r := h.done(t, "failed", before); !strings.Contains(r.Reason, "nothing changed") {
			t.Error(r.Reason)
		}
	})
	t.Run("killed after the outcome", func(t *testing.T) {
		h := newHost(t)
		h.stage(t, after, true)
		must(t, h.Apply(t.Context()))
		must(t, os.Mkdir(workDir(), 0o700))
		stateLock.Close()
		must(t, h.Resume(t.Context()))
		h.done(t, "success", after)
	})
	t.Run("nothing to resume", func(t *testing.T) {
		h := newHost(t)
		must(t, h.Resume(t.Context()))
	})
}

func TestStager_RefusesBeforeDownloading(t *testing.T) {
	setup := func(t *testing.T) (*host, *Stager) {
		h := newHost(t)
		return h, &Stager{readUnit: h.readUnit}
	}
	reason := func(err error) string {
		var pe *PreconditionError
		if errors.As(err, &pe) {
			return pe.Reason
		}
		return ""
	}
	setVar(t, &unitState, func(string) (string, error) { return "inactive", nil })
	_, s := setup(t)
	if err := s.checkHost(after); reason(err) != ReasonUnitsStopped {
		t.Errorf("a stopped path unit: %v", err)
	}
	// Without D-Bus systemctl can't answer; the unit may still be running.
	setVar(t, &unitState, func(string) (string, error) {
		return "", errors.New("systemctl show: Failed to connect to bus: No such file or directory")
	})
	_, s = setup(t)
	if err := s.checkHost(after); reason(err) != ReasonHost || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Errorf("no D-Bus: %v", err)
	}
	setVar(t, &unitState, func(string) (string, error) { return "active", nil })
	h, s := setup(t)
	if err := s.checkHost(after); err != nil {
		t.Errorf("a good host: %v", err)
	}
	if err := s.checkHost(before); reason(err) != ReasonHost || !strings.Contains(err.Error(), "restart runed") {
		t.Errorf("already installed: %v", err)
	}
	if err := s.checkHost(older); reason(err) != ReasonNeedsPermit {
		t.Errorf("a downgrade: %v", err)
	}
	h.write(t, "etc/allow-downgrade", older+"\n")
	if err := s.checkHost(older); err != nil {
		t.Errorf("an allowed downgrade: %v", err)
	}
	if err := os.Remove(h.path("etc/runefile.toml")); err != nil {
		t.Fatal(err)
	}
	if err := s.checkHost(after); reason(err) != ReasonHost {
		t.Errorf("no runefile: %v", err)
	}
}

// Slow is fine, as long as it's the new version that answers. Silence, the old
// version and crashes aren't.
func TestStart(t *testing.T) {
	yes, no := true, false
	answer := func(v string, ready *bool) *generated.GetServerVersionResponse {
		return &generated.GetServerVersionResponse{Version: v, Ready: ready}
	}
	oldOne, starting, up := answer(before, &yes), answer(after, &no), answer(after, &yes)
	type step struct {
		at       time.Duration
		resp     *generated.GetServerVersionResponse
		restarts int
		failed   bool
	}
	for _, c := range []struct {
		name  string
		steps []step // the last one must decide
		err   string // "": up
	}{
		{"quick", []step{{0, nil, 0, false}, {5 * time.Second, up, 0, false}}, ""},
		{"a release that doesn't report ready", []step{{0, answer(after, nil), 0, false}}, ""},
		{"ready after 14 minutes", []step{{time.Minute, starting, 0, false}, {3 * time.Minute, starting, 0, false}, {6 * time.Minute, starting, 0, false},
			{9 * time.Minute, starting, 0, false}, {12 * time.Minute, starting, 0, false}, {14 * time.Minute, up, 0, false}}, ""},
		{"still not ready after 15", []step{{time.Minute, starting, 0, false}, {13 * time.Minute, starting, 0, false}, {15*time.Minute + time.Second, starting, 0, false}}, "wasn't ready after 15m"},
		{"silent", []step{{179 * time.Second, nil, 0, false}, {181 * time.Second, nil, 0, false}}, "did not answer"},
		{"the old version", []step{{179 * time.Second, oldOne, 0, false}, {181 * time.Second, oldOne, 0, false}}, "did not answer as " + after},
		{"silent after it had answered", []step{{time.Minute, starting, 0, false}, {239 * time.Second, nil, 0, false}, {241 * time.Second, nil, 0, false}}, "stopped answering"},
		{"a crash or two", []step{{time.Second, nil, 2, false}, {10 * time.Second, up, 2, false}}, ""},
		{"keeps crashing", []step{{time.Second, starting, 2, false}, {10 * time.Second, starting, 3, false}}, "keeps crashing"},
		{"systemd gave up", []step{{time.Second, nil, 1, true}}, "keeps crashing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			began := time.Now()
			s := newStart(after, true, verifyBudget, began, runedState{restarts: 7})
			for i, st := range c.steps {
				up, err := s.look(began.Add(st.at), st.resp, runedState{restarts: 7 + st.restarts, failed: st.failed})
				last := i == len(c.steps)-1
				switch {
				case !last && (up || err != nil):
					t.Fatalf("after %s: up %v, %v", st.at, up, err)
				case last && c.err == "" && (!up || err != nil):
					t.Errorf("want up, got %v, %v", up, err)
				case last && c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
					t.Errorf("want %q, got %v, %v", c.err, up, err)
				}
			}
		})
	}
}

// holdFakes answers with looks, then up, and gives systemd's states by read:
// none where errs says so, else from states, else running.
func holdFakes(looks []*generated.GetServerVersionResponse, up *generated.GetServerVersionResponse, states map[int]runedState, running runedState, errs map[int]bool) (func() *generated.GetServerVersionResponse, func() (runedState, error)) {
	n, asked := 0, 0
	ask := func() *generated.GetServerVersionResponse {
		defer func() { asked++ }()
		if asked < len(looks) {
			return looks[asked]
		}
		return up
	}
	state := func() (runedState, error) {
		defer func() { n++ }()
		if errs[n] {
			return runedState{}, errors.New("systemctl: Failed to connect to bus")
		}
		if st, ok := states[n]; ok {
			return st, nil
		}
		return running, nil
	}
	return ask, state
}

func TestStart_Hold(t *testing.T) {
	yes, no := true, false
	up := &generated.GetServerVersionResponse{Version: after, Ready: &yes}
	starting := &generated.GetServerVersionResponse{Version: after, Ready: &no}
	oldOne := &generated.GetServerVersionResponse{Version: before, Ready: &yes}
	const poll, d = time.Millisecond, 50 * time.Millisecond
	type looks = []*generated.GetServerVersionResponse // then up, for as long as it takes
	running := runedState{pid: 1, restarts: 2}         // two restarts before it answered
	for _, c := range []struct {
		name   string
		looks  looks
		states map[int]runedState // by look, else running; look 0 is before the first
		errs   map[int]bool       // looks at which systemctl gives no state
		err    string
	}{
		{"stays up", nil, nil, nil, ""},
		{"a crash after 20 s", looks{up, up}, map[int]runedState{3: {pid: 2, restarts: 3}}, nil, "restarted"},
		{"restarted, same count", nil, map[int]runedState{2: {pid: 7, restarts: 2}}, nil, "restarted"},
		{"systemd gave up", nil, map[int]runedState{2: {restarts: 2, failed: true}}, nil, "restarted"},
		{"the old version again", looks{up, oldOne}, nil, nil, "then as"},
		{"silent three times", looks{up, nil, starting, nil}, nil, nil, "stopped answering"},
		{"silent once", looks{nil}, nil, nil, ""},
		{"systemd didn't answer once", nil, nil, map[int]bool{2: true}, ""},
		{"systemd didn't answer at first", nil, nil, map[int]bool{0: true}, ""},
		{"a restart while systemd didn't answer", nil, map[int]runedState{1: {pid: 2, restarts: 3}}, map[int]bool{0: true}, "restarted"},
		{"systemd never answers", nil, nil, map[int]bool{1: true, 2: true, 3: true}, "stopped answering"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStart(after, true, verifyBudget, time.Now(), running)
			ask, state := holdFakes(c.looks, up, c.states, running, c.errs)
			began := time.Now()
			err := s.hold(t.Context(), ask, state, d, poll)
			switch {
			case c.err == "" && err != nil:
				t.Errorf("want kept, got %v", err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("want %q, got %v", c.err, err)
			case c.err != "" && time.Since(began) >= d:
				t.Errorf("gave up only at the end, after %s", time.Since(began))
			}
		})
	}

	// A bad look that ends the watch is followed by more, not taken as a crash.
	s := newStart(after, true, verifyBudget, time.Now(), runedState{})
	end, missed := time.Now().Add(d), false
	ask := func() *generated.GetServerVersionResponse {
		if time.Now().Before(end) || missed {
			return up
		}
		missed = true
		return nil
	}
	if err := s.hold(t.Context(), ask, func() (runedState, error) { return running, nil }, d, poll); err != nil {
		t.Errorf("a miss at the end: want kept, got %v", err)
	}
}

// A file size limit stands in for a full disk: nothing can be written, but files
// can still be linked. In a process of its own, because the limit also hits the
// log that `go test` keeps of this one.
func TestRestore_WithoutSpace(t *testing.T) {
	const child = "RUNE_TEST_WITHOUT_SPACE"
	if os.Getenv(child) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRestore_WithoutSpace$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: TestRestore_WithoutSpace") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	h := newHost(t)
	must(t, makeStateDir())
	p := &pending{To: after, Runed: h.path("bin/runed")}
	must(t, p.keep(p.rune(), p.Runed))
	h.write(t, "bin/rune", "rune "+after)
	h.write(t, "bin/runed", "runed "+after)

	var limit syscall.Rlimit
	must(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit))
	must(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: limit.Max}))
	err := p.restore()
	must(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit))
	must(t, err)
	if v := h.version(t); v != before {
		t.Errorf("installed is %s", v)
	}
	if fi, err := os.Stat(p.Runed); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("runed: %v, %v", fi.Mode(), err)
	}
}

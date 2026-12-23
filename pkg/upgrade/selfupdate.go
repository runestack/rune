package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// ErrBinaryNotWritable means the CLI cannot replace its own binary — a
// root-installed binary run from a non-root shell. The CLI turns this into
// the exact command to run; we never escalate privileges ourselves.
type ErrBinaryNotWritable struct {
	Path string
	Err  error
}

func (e *ErrBinaryNotWritable) Error() string {
	return fmt.Sprintf("cannot write %s: %v", e.Path, e.Err)
}

func (e *ErrBinaryNotWritable) Unwrap() error { return e.Err }

// OwnPath is the file that SelfUpdate replaces.
func OwnPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// ownPath is OwnPath, a variable only for tests.
var ownPath = OwnPath

// SelfUpdate downloads the CLI tarball for this platform, verifies it
// against the provided digest, and atomically replaces the running binary
// (write beside it, rename over — the standard self-replace).
func SelfUpdate(ctx context.Context, hc *http.Client, tag, wantSHA string) (string, error) {
	exe, err := ownPath()
	if err != nil {
		return "", err
	}
	removeLeftovers(filepath.Dir(exe))

	asset := CLIAsset(runtime.GOOS, runtime.GOARCH)
	resp, err := fetchWithRetry(ctx, hc, DownloadURL(tag, asset))
	if err != nil {
		return exe, err
	}
	defer resp.Body.Close()

	tmpDir, err := os.MkdirTemp("", "rune-upgrade-*")
	if err != nil {
		return exe, err
	}
	defer os.RemoveAll(tmpDir)

	tarPath := filepath.Join(tmpDir, asset)
	got, err := downloadTo(tarPath, resp.Body)
	if err != nil {
		return exe, err
	}
	if err := VerifyDigest(got, wantSHA); err != nil {
		return exe, fmt.Errorf("%s: %w", asset, err)
	}

	newBin := filepath.Join(tmpDir, "rune")
	if err := untarBinary(tarPath, "rune", newBin); err != nil {
		return exe, err
	}

	// A new file with a name nobody can guess: the directory may be writable by
	// others, and a link planted under a fixed name would redirect the write.
	staged, err := os.CreateTemp(filepath.Dir(exe), ".rune.new-*")
	if err == nil {
		err = copyExecutable(newBin, staged)
		if err == nil {
			// Where it will run, not in the temp dir, which may be noexec. With
			// an empty home: the user's config is no business of this check.
			err = checkRuns(ctx, tag, staged.Name(), []string{"HOME=" + tmpDir, "RUNE_CLI_CONFIG=" + filepath.Join(tmpDir, "none.yaml")}, "version", "--client")
		}
		if err == nil {
			err = os.Rename(staged.Name(), exe)
		}
		if err != nil {
			_ = os.Remove(staged.Name())
		}
	}
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return exe, &ErrBinaryNotWritable{Path: exe, Err: err}
		}
		return exe, err
	}
	return exe, nil
}

// checkRuns runs a new binary's version command before it replaces anything,
// so that a release built for another machine, or one that says it is another
// version, is refused while the old binary is still in place.
func checkRuns(ctx context.Context, version, path string, env []string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- a binary whose checksum the release vouched for
	cmd.Dir = filepath.Dir(path)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if said := firstLine(strings.TrimSpace(string(out))); said != "" {
			err = fmt.Errorf("%w: %s", err, said)
		}
		return fmt.Errorf("the new %s doesn't run here, so nothing was replaced: %w", filepath.Base(path), err)
	}
	if !slices.Contains(strings.Fields(string(out)), version) {
		return fmt.Errorf("the new %s doesn't say it is %s, so nothing was replaced: %q", filepath.Base(path), version, firstLine(strings.TrimSpace(string(out))))
	}
	return nil
}

// removeLeftovers removes what an update that was cut short left beside the
// binary: only our own regular files, and only ones old enough that no update
// can still be writing them.
func removeLeftovers(dir string) {
	left, _ := filepath.Glob(filepath.Join(dir, ".rune.new-*"))
	for _, p := range left {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || time.Since(fi.ModTime()) < time.Hour {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int64(st.Uid) != int64(os.Getuid()) {
			continue
		}
		_ = os.Remove(p)
	}
}

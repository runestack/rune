package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// serveFiles answers every request for a release asset with its bytes.
type serveFiles map[string][]byte

func (s serveFiles) RoundTrip(r *http.Request) (*http.Response, error) {
	b, ok := s[filepath.Base(r.URL.Path)]
	if !ok {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil)), Request: r}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: r}, nil
}

func cliTarball(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	noErr(t, tw.WriteHeader(&tar.Header{Name: "rune", Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte(content))
	noErr(t, err)
	noErr(t, tw.Close())
	noErr(t, gz.Close())
	return buf.Bytes()
}

// A directory that others can write to may hold a link where the new binary
// is staged. The update must not write through it.
func TestSelfUpdate_DoesNotFollowAPlantedLink(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "rune")
	noErr(t, os.WriteFile(exe, []byte("old"), 0o755))
	victim := filepath.Join(t.TempDir(), "victim")
	noErr(t, os.WriteFile(victim, []byte("untouched"), 0o644))
	noErr(t, os.Symlink(victim, filepath.Join(dir, ".rune.new")))
	setVar(t, &ownPath, func() (string, error) { return exe, nil })

	tarball := cliTarball(t, newCLI)
	sum := sha256.Sum256(tarball)
	hc := &http.Client{Transport: serveFiles{CLIAsset(runtime.GOOS, runtime.GOARCH): tarball}}
	if _, err := SelfUpdate(t.Context(), hc, "v0.0.1-dev.999", hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}

	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Errorf("the planted link's target was written: %q", b)
	}
	if b, _ := os.ReadFile(exe); string(b) != newCLI {
		t.Errorf("the binary wasn't replaced: %q", b)
	}
	if fi, err := os.Stat(exe); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the new binary isn't executable by everyone: %v %v", fi.Mode(), err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".rune.new-*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

const newCLI = "#!/bin/sh\necho 'Client:'; echo '  Version:    v0.0.1-dev.999'\n"

// A release built for another machine, or for another version, must leave the
// old binary in place.
func TestSelfUpdate_RefusesWhatDoesntRun(t *testing.T) {
	for _, c := range []struct{ name, binary, want string }{
		{"another machine's", "\x7fELF built for another machine", "the new rune doesn't run here"},
		{"another version's", "#!/bin/sh\necho '  Version:    v0.0.1-dev.998'\n", "the new rune doesn't say it is v0.0.1-dev.999"},
		{"one that fails", "#!/bin/sh\necho 'it says why' >&2; exit 3\n", "it says why"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "rune")
			noErr(t, os.WriteFile(exe, []byte("old"), 0o755))
			setVar(t, &ownPath, func() (string, error) { return exe, nil })
			tarball := cliTarball(t, c.binary)
			sum := sha256.Sum256(tarball)
			hc := &http.Client{Transport: serveFiles{CLIAsset(runtime.GOOS, runtime.GOARCH): tarball}}
			_, err := SelfUpdate(t.Context(), hc, "v0.0.1-dev.999", hex.EncodeToString(sum[:]))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if b, _ := os.ReadFile(exe); string(b) != "old" {
				t.Errorf("the binary was replaced: %q", b)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, ".rune.new-*")); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// The check doesn't read the user's config, and an update cleans up after one
// that was cut short.
func TestSelfUpdate_IgnoresTheConfigAndLeftovers(t *testing.T) {
	home := t.TempDir()
	noErr(t, os.MkdirAll(filepath.Join(home, ".rune"), 0o700))
	noErr(t, os.WriteFile(filepath.Join(home, ".rune", "config.yaml"), []byte("{broken"), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("RUNE_CLI_CONFIG", "")
	dir := t.TempDir()
	exe := filepath.Join(dir, "rune")
	noErr(t, os.WriteFile(exe, []byte("old"), 0o755))
	old, fresh := filepath.Join(dir, ".rune.new-1"), filepath.Join(dir, ".rune.new-2")
	noErr(t, os.WriteFile(old, []byte("x"), 0o600))
	noErr(t, os.WriteFile(fresh, []byte("x"), 0o600))
	then := time.Now().Add(-2 * time.Hour)
	noErr(t, os.Chtimes(old, then, then))
	setVar(t, &ownPath, func() (string, error) { return exe, nil })

	binary := "#!/bin/sh\n[ -e \"$HOME/.rune/config.yaml\" ] && { echo 'broken config' >&2; exit 1; }\necho '  Version:    v0.0.1-dev.999'\n"
	tarball := cliTarball(t, binary)
	sum := sha256.Sum256(tarball)
	hc := &http.Client{Transport: serveFiles{CLIAsset(runtime.GOOS, runtime.GOARCH): tarball}}
	if _, err := SelfUpdate(t.Context(), hc, "v0.0.1-dev.999", hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old leftover stayed: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a fresh one, perhaps another update's, went: %v", err)
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

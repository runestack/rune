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
	"testing"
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

	tarball := cliTarball(t, "new")
	sum := sha256.Sum256(tarball)
	hc := &http.Client{Transport: serveFiles{CLIAsset(runtime.GOOS, runtime.GOARCH): tarball}}
	if _, err := SelfUpdate(t.Context(), hc, "v0.0.1-dev.999", hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}

	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Errorf("the planted link's target was written: %q", b)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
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

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

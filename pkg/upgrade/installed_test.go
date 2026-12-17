package upgrade

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildWithVersion builds a small program that records a version as a release
// build of runed does, "" for none.
func buildWithVersion(t *testing.T, out, version string) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod":  "module example.test/runed\n\ngo 1.21\n",
		"main.go": "package main\n\nfunc main() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"build", "-o", out}
	if version != "" {
		args = append(args, "-ldflags", "-X github.com/runestack/rune/pkg/version.BuildTime=now -X "+versionFlag+version)
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off", "GOPROXY=off", "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
}

func TestInstalledVersion(t *testing.T) {
	dir := t.TempDir()
	release, source := filepath.Join(dir, "release"), filepath.Join(dir, "source")
	buildWithVersion(t, release, "v0.0.1-dev.150")
	buildWithVersion(t, source, "")

	if v, err := InstalledVersion(release); err != nil || v != "v0.0.1-dev.150" {
		t.Fatalf("release build: %q, %v", v, err)
	}
	if v, err := InstalledVersion(source); err == nil {
		t.Fatalf("a build without a version said %q", v)
	}
	if _, err := InstalledVersion(filepath.Join(dir, "none")); err == nil {
		t.Fatal("a missing file should be an error")
	}
}

func TestHasApplier(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other")
	buildWithVersion(t, other, "v0.0.1-dev.150")
	if ok, err := HasApplier(other); err != nil || ok {
		t.Fatalf("a program without the applier: %v, %v", ok, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := HasApplier(self); err != nil || !ok {
		t.Fatalf("this program has the applier: %v, %v", ok, err)
	}
	// Across the boundary of the pieces it is read in, and at the very end.
	for _, before := range []int{1<<20 - 1, 1<<20 - len(applierMarker) + 1, 1 << 20, 2<<20 - 30} {
		if err := os.WriteFile(other, append(make([]byte, before), applierMarker...), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := HasApplier(other); err != nil || !ok {
			t.Errorf("after %d bytes: %v, %v", before, ok, err)
		}
	}
}

// The installers search for the marker themselves.
func TestApplierMarkerInInstallers(t *testing.T) {
	for _, s := range []string{"install-server.sh", "upgrade-server.sh"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "scripts", s))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), applierMarker) {
			t.Errorf("%s searches for another marker", s)
		}
	}
}

func TestNeedsPermit(t *testing.T) {
	for _, c := range []struct {
		target, installed string
		want              bool
	}{
		{"v0.0.1-dev.151", "v0.0.1-dev.150", false},
		{"v0.0.1-dev.150", "v0.0.1-dev.150", false},
		{"v0.0.1-dev.99", "v0.0.1-dev.150", true},
		// Built from source, three commits after dev.150.
		{"v0.0.1-dev.151", "v0.0.1-dev.150-3-g884716c", false},
		{"v0.0.1-dev.151", "v0.0.1-dev.150-3-g884716c-dirty", false},
		{"v0.0.1-dev.150", "v0.0.1-dev.150-3-g884716c", true},
		{"v0.0.1-dev.150-3-g884716c", "v0.0.1-dev.150-3-g884716c", false},
		{"v0.0.1-dev.151", "", true},
		{"v0.0.1-dev.151", "dev", true},
	} {
		if got := needsPermit(c.target, c.installed); got != c.want {
			t.Errorf("%q over %q: %v", c.target, c.installed, got)
		}
	}
}

func TestCheckRootOwned(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	setVar(t, &trustedBase, base)
	setVar(t, &trustedUID, uint32(os.Getuid()))
	bin := filepath.Join(base, "bin")
	file := filepath.Join(bin, "runed")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkRootOwned(file); err != nil {
		t.Fatalf("a good path: %v", err)
	}
	refused := func(what, path, want string) {
		t.Helper()
		if err := checkRootOwned(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	refused("through a symlink", filepath.Join(link, "runed"), "symlink")
	refused("outside", filepath.Dir(base), "absolute")
	for _, p := range []string{file, bin, base} {
		if err := os.Chmod(p, 0o775); err != nil {
			t.Fatal(err)
		}
		refused("group may write to "+p, file, "chmod go-w "+p)
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	setVar(t, &trustedUID, uint32(os.Getuid()+1))
	refused("another owner", file, "chown root:root")
}

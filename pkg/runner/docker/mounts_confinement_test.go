package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// A projection key or path containing ".." must not make the runner write
// outside the per-mount directory; the runner refuses it. The target here is
// harmless (one level above the runner's own temp dir).
func TestSecretMountItemPathCannotEscape(t *testing.T) {
	marker := fmt.Sprintf("rune-escape-proof-%d.txt", time.Now().UnixNano())
	rsm := types.ResolvedSecretMount{
		Name:      "evil",
		MountPath: "/etc/secret",
		Data:      map[string]string{"k": "ESCAPED"},
		Items:     []types.KeyToPath{{Key: "k", Path: "../" + marker}},
	}

	m := &mountMaterializer{}
	mounts, err := m.prepareSecretMounts([]types.ResolvedSecretMount{rsm})
	if err == nil {
		// If it somehow succeeded, make sure nothing landed outside the mount dir.
		if len(mounts) > 0 {
			escaped := filepath.Join(filepath.Dir(mounts[0].Source), marker)
			os.Remove(escaped)
			os.RemoveAll(mounts[0].Source)
			if _, statErr := os.Stat(escaped); statErr == nil {
				t.Fatalf("escape not prevented: wrote %q outside the mount dir", escaped)
			}
		}
		t.Fatal("expected a traversal path to be refused, got nil error")
	}
	// Belt and braces: the escaped file must not exist anywhere obvious.
	if _, statErr := os.Stat(filepath.Join(os.TempDir(), marker)); statErr == nil {
		os.Remove(filepath.Join(os.TempDir(), marker))
		t.Fatalf("escape not prevented: file landed in the temp root")
	}
}

func TestSecretMountDataKeyCannotEscape(t *testing.T) {
	marker := fmt.Sprintf("rune-escape-key-%d.txt", time.Now().UnixNano())
	rsm := types.ResolvedSecretMount{
		Name:      "evil2",
		MountPath: "/etc/secret",
		Data:      map[string]string{"../" + marker: "ESCAPED-KEY"},
	}
	m := &mountMaterializer{}
	if _, err := m.prepareSecretMounts([]types.ResolvedSecretMount{rsm}); err == nil {
		os.Remove(filepath.Join(os.TempDir(), marker))
		t.Fatal("expected a traversal data key to be refused, got nil error")
	}
}

// A normal projection — a sub-directory, and a leading-slash path that earlier
// releases joined inside the mount dir — still lands inside it.
func TestSecretMountNormalProjectionWorks(t *testing.T) {
	rsm := types.ResolvedSecretMount{
		Name:      "ok",
		MountPath: "/etc/secret",
		Data:      map[string]string{"tls.crt": "CERT", "nested": "N", "rooted": "R"},
		Items: []types.KeyToPath{
			{Key: "nested", Path: "sub/dir/file"},
			{Key: "rooted", Path: "/leading-slash"}, // kept inside, as on earlier releases
		},
	}
	m := &mountMaterializer{}
	mounts, err := m.prepareSecretMounts([]types.ResolvedSecretMount{rsm})
	if err != nil {
		t.Fatalf("valid projection rejected: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(mounts[0].Source)) })
	for _, rel := range []string{"tls.crt", "sub/dir/file", "leading-slash"} {
		if _, err := os.Stat(filepath.Join(mounts[0].Source, rel)); err != nil {
			t.Errorf("expected projected file %q inside the mount dir: %v", rel, err)
		}
	}
}

// The same confinement must hold for configmap mounts, not only secrets: an
// item path or a data key with ".." is refused, and a normal projection —
// including a leading-slash path kept inside the mount — still lands inside it.
func TestConfigmapMountItemPathCannotEscape(t *testing.T) {
	marker := fmt.Sprintf("rune-escape-cfg-%d.txt", time.Now().UnixNano())
	rcm := types.ResolvedConfigmapMount{
		Name:      "evilcfg",
		MountPath: "/etc/config",
		Data:      map[string]string{"k": "ESCAPED"},
		Items:     []types.KeyToPath{{Key: "k", Path: "../" + marker}},
	}
	m := &mountMaterializer{}
	mounts, err := m.prepareConfigmapsMounts([]types.ResolvedConfigmapMount{rcm})
	if err == nil {
		if len(mounts) > 0 {
			escaped := filepath.Join(filepath.Dir(mounts[0].Source), marker)
			os.Remove(escaped)
			os.RemoveAll(mounts[0].Source)
			if _, statErr := os.Stat(escaped); statErr == nil {
				t.Fatalf("escape not prevented: wrote %q outside the mount dir", escaped)
			}
		}
		t.Fatal("expected a traversal path to be refused, got nil error")
	}
	if _, statErr := os.Stat(filepath.Join(os.TempDir(), marker)); statErr == nil {
		os.Remove(filepath.Join(os.TempDir(), marker))
		t.Fatalf("escape not prevented: file landed in the temp root")
	}
}

func TestConfigmapMountDataKeyCannotEscape(t *testing.T) {
	marker := fmt.Sprintf("rune-escape-cfgkey-%d.txt", time.Now().UnixNano())
	rcm := types.ResolvedConfigmapMount{
		Name:      "evilcfg2",
		MountPath: "/etc/config",
		Data:      map[string]string{"../" + marker: "ESCAPED-KEY"},
	}
	m := &mountMaterializer{}
	if _, err := m.prepareConfigmapsMounts([]types.ResolvedConfigmapMount{rcm}); err == nil {
		os.Remove(filepath.Join(os.TempDir(), marker))
		t.Fatal("expected a traversal data key to be refused, got nil error")
	}
}

func TestConfigmapMountNormalProjectionWorks(t *testing.T) {
	rcm := types.ResolvedConfigmapMount{
		Name:      "okcfg",
		MountPath: "/etc/config",
		Data:      map[string]string{"app.conf": "C", "nested": "N", "rooted": "R"},
		Items: []types.KeyToPath{
			{Key: "nested", Path: "sub/dir/file"},
			{Key: "rooted", Path: "/leading-slash"},
		},
	}
	m := &mountMaterializer{}
	mounts, err := m.prepareConfigmapsMounts([]types.ResolvedConfigmapMount{rcm})
	if err != nil {
		t.Fatalf("valid projection rejected: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(mounts[0].Source)) })
	for _, rel := range []string{"app.conf", "sub/dir/file", "leading-slash"} {
		if _, err := os.Stat(filepath.Join(mounts[0].Source, rel)); err != nil {
			t.Errorf("expected projected file %q inside the mount dir: %v", rel, err)
		}
	}
}

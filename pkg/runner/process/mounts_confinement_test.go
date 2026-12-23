package process

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// The process runner confines projected mount files to the mount directory the
// same way the docker runner does: an item path or a data key with ".." is
// refused (it does not write above the mount dir), while a sub-directory and a
// leading-slash path land inside it. The mount dir is a throwaway temp dir, so
// an "escape" would only reach its parent, also under the test's temp dir.
func TestProcessRunner_SecretMountConfinement(t *testing.T) {
	r := &ProcessRunner{}

	t.Run("item path cannot escape", func(t *testing.T) {
		base := t.TempDir()
		mp := filepath.Join(base, "mount")
		marker := fmt.Sprintf("esc-%d", time.Now().UnixNano())
		_, err := r.materializeSecretMounts([]types.ResolvedSecretMount{{
			Name: "s", MountPath: mp, Data: map[string]string{"k": "X"},
			Items: []types.KeyToPath{{Key: "k", Path: "../" + marker}},
		}})
		if err == nil {
			t.Fatal("escaping item path should be refused")
		}
		if _, statErr := os.Stat(filepath.Join(base, marker)); statErr == nil {
			t.Fatalf("escape not prevented: wrote above the mount dir")
		}
	})

	t.Run("data key cannot escape (no items)", func(t *testing.T) {
		base := t.TempDir()
		mp := filepath.Join(base, "mount")
		marker := fmt.Sprintf("esckey-%d", time.Now().UnixNano())
		_, err := r.materializeSecretMounts([]types.ResolvedSecretMount{{
			Name: "s", MountPath: mp, Data: map[string]string{"../" + marker: "X"},
		}})
		if err == nil {
			t.Fatal("escaping data key should be refused")
		}
		if _, statErr := os.Stat(filepath.Join(base, marker)); statErr == nil {
			t.Fatalf("escape not prevented: wrote above the mount dir")
		}
	})

	t.Run("sub-dir and leading slash stay inside", func(t *testing.T) {
		mp := filepath.Join(t.TempDir(), "mount")
		if _, err := r.materializeSecretMounts([]types.ResolvedSecretMount{{
			Name: "s", MountPath: mp,
			Data: map[string]string{"nested": "N", "rooted": "R"},
			Items: []types.KeyToPath{
				{Key: "nested", Path: "sub/dir/file"},
				{Key: "rooted", Path: "/leading"},
			},
		}}); err != nil {
			t.Fatalf("valid projection rejected: %v", err)
		}
		for _, rel := range []string{"sub/dir/file", "leading"} {
			if _, err := os.Stat(filepath.Join(mp, rel)); err != nil {
				t.Errorf("expected %q inside the mount dir: %v", rel, err)
			}
		}
	})
}

// The same, for configmap mounts through the process runner.
func TestProcessRunner_ConfigmapMountConfinement(t *testing.T) {
	r := &ProcessRunner{}

	t.Run("item path cannot escape", func(t *testing.T) {
		base := t.TempDir()
		mp := filepath.Join(base, "mount")
		marker := fmt.Sprintf("esccfg-%d", time.Now().UnixNano())
		_, err := r.materializeConfigMounts([]types.ResolvedConfigmapMount{{
			Name: "c", MountPath: mp, Data: map[string]string{"k": "X"},
			Items: []types.KeyToPath{{Key: "k", Path: "../" + marker}},
		}})
		if err == nil {
			t.Fatal("escaping item path should be refused")
		}
		if _, statErr := os.Stat(filepath.Join(base, marker)); statErr == nil {
			t.Fatalf("escape not prevented: wrote above the mount dir")
		}
	})

	t.Run("data key cannot escape (no items)", func(t *testing.T) {
		base := t.TempDir()
		mp := filepath.Join(base, "mount")
		marker := fmt.Sprintf("esccfgkey-%d", time.Now().UnixNano())
		_, err := r.materializeConfigMounts([]types.ResolvedConfigmapMount{{
			Name: "c", MountPath: mp, Data: map[string]string{"../" + marker: "X"},
		}})
		if err == nil {
			t.Fatal("escaping data key should be refused")
		}
		if _, statErr := os.Stat(filepath.Join(base, marker)); statErr == nil {
			t.Fatalf("escape not prevented: wrote above the mount dir")
		}
	})
}

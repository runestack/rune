package docker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/types"
)

// Secret material must not be readable by other local users: the bind-mounted
// dir sits inside a 0700 parent that only runed can enter, while the inner dir
// keeps a traversable mode so a container running as another user can read it.
func TestSecretMountOuterDirIsPrivate(t *testing.T) {
	rsm := types.ResolvedSecretMount{
		Name:      "creds",
		MountPath: "/etc/secret",
		Data:      map[string]string{"token": "s3cr3t"},
	}
	m := &mountMaterializer{}
	mounts, err := m.prepareSecretMounts([]types.ResolvedSecretMount{rsm})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	inner := mounts[0].Source
	outer := filepath.Dir(inner)
	t.Cleanup(func() { os.RemoveAll(outer) })

	oi, err := os.Stat(outer)
	if err != nil {
		t.Fatalf("stat outer: %v", err)
	}
	if perm := oi.Mode().Perm(); perm != 0o700 {
		t.Errorf("outer dir mode = %o, want 0700 (no access for other local users)", perm)
	}

	ii, err := os.Stat(inner)
	if err != nil {
		t.Fatalf("stat inner: %v", err)
	}
	if perm := ii.Mode().Perm(); perm&0o011 == 0 {
		t.Errorf("inner dir mode = %o, want traversable for the container user", perm)
	}
}

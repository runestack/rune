// Secret/configmap mount materialization. Split from runner.go
// (RUNE-312).

package docker

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker/docker/api/types/mount"
	"github.com/runestack/rune/pkg/types"
)

// mountMaterializer turns resolved secret/config mounts into host-side
// files and docker mount.Mount entries (RUNE-312 Phase 2). Stateless:
// constructed from the four DockerConfig FileMode fields alone, so the
// runner's mounter() can derive one lazily and bare-struct tests keep
// working. Zero-valued modes fall back to the historical defaults at
// the use sites.
type mountMaterializer struct {
	secretDirMode  os.FileMode
	secretFileMode os.FileMode
	configDirMode  os.FileMode
	configFileMode os.FileMode
}

func newMountMaterializer(cfg *DockerConfig) *mountMaterializer {
	if cfg == nil {
		return &mountMaterializer{}
	}
	return &mountMaterializer{
		secretDirMode:  cfg.SecretDirMode,
		secretFileMode: cfg.SecretFileMode,
		configDirMode:  cfg.ConfigDirMode,
		configFileMode: cfg.ConfigFileMode,
	}
}

// mounter returns the wired materializer, deriving one from config for
// bare-struct callers (it is stateless, so this is equivalent).
func (r *DockerRunner) mounter() *mountMaterializer {
	if r.mounts != nil {
		return r.mounts
	}
	return newMountMaterializer(r.config)
}

// Thin delegators: init.go and config translation call these on the
// runner; the logic lives on mountMaterializer.
func (r *DockerRunner) prepareSecretMounts(secretMounts []types.ResolvedSecretMount) ([]mount.Mount, error) {
	return r.mounter().prepareSecretMounts(secretMounts)
}

func (r *DockerRunner) prepareConfigmapsMounts(configMounts []types.ResolvedConfigmapMount) ([]mount.Mount, error) {
	return r.mounter().prepareConfigmapsMounts(configMounts)
}

// prepareSecretMounts creates temporary files and Docker mounts for secret mounts
func (m *mountMaterializer) prepareSecretMounts(secretMounts []types.ResolvedSecretMount) ([]mount.Mount, error) {
	var mounts []mount.Mount

	for _, secretMount := range secretMounts {
		dirMode := m.secretDirMode
		if dirMode == 0 {
			dirMode = 0o755
		}
		fileMode := m.secretFileMode
		if fileMode == 0 {
			fileMode = 0o444
		}
		// A 0700 outer dir keeps other local users out of the secret material;
		// the inner dir carries dirMode (0755 default) so a container running as a
		// different user can still traverse and read the files Docker bind-mounts.
		outer, inner, err := newConfinedMountDir(fmt.Sprintf("rune-secret-%s-", secretMount.Name), dirMode)
		if err != nil {
			return nil, fmt.Errorf("failed to create temp directory for secret mount %s: %w", secretMount.Name, err)
		}
		// Open the inner dir as a root so a projection key or path containing ".."
		// (or a symlink) cannot write outside it. Stored services skip spec
		// validation, so this is the backstop that actually contains the write.
		root, err := os.OpenRoot(inner)
		if err != nil {
			os.RemoveAll(outer)
			return nil, fmt.Errorf("failed to open secret mount dir: %w", err)
		}
		for key, value := range secretMount.Data {
			rel := projectedRelPath(key, secretMount.Items)
			data := []byte(value)
			if decoded, ok := decodeIfBase64(value); ok {
				data = decoded
			}
			if err := writeConfinedMountFile(root, rel, data, fileMode, dirMode); err != nil {
				root.Close()
				os.RemoveAll(outer)
				return nil, fmt.Errorf("secret mount %q: cannot project key %q to %q inside the mount: %w", secretMount.Name, key, rel, err)
			}
		}
		root.Close()

		// Create Docker mount
		dockerMount := mount.Mount{
			Type:        mount.TypeBind,
			Source:      inner,
			Target:      secretMount.MountPath,
			ReadOnly:    true,
			BindOptions: &mount.BindOptions{},
		}

		mounts = append(mounts, dockerMount)
	}

	return mounts, nil
}

// newConfinedMountDir makes a per-mount directory whose contents no other local
// user can reach: a 0700 outer dir (owned by runed) holding an inner "data" dir
// at innerMode. Docker bind-mounts the inner dir, and a container running as a
// different user can still traverse it, but a local user cannot enter the 0700
// outer to reach it — secrets were previously left world-readable in /tmp.
// Returns the outer (remove this to clean up) and the inner (bind this).
func newConfinedMountDir(prefix string, innerMode os.FileMode) (outer, inner string, err error) {
	outer, err = os.MkdirTemp("", prefix) // MkdirTemp creates 0700; do not widen it
	if err != nil {
		return "", "", err
	}
	inner = filepath.Join(outer, "data")
	if err := os.Mkdir(inner, 0o700); err != nil {
		os.RemoveAll(outer)
		return "", "", err
	}
	if err := os.Chmod(inner, innerMode); err != nil {
		os.RemoveAll(outer)
		return "", "", err
	}
	return outer, inner, nil
}

// projectedRelPath returns the path (relative to the mount dir) a key projects
// to: its items[].path when mapped and non-empty, otherwise the key itself.
func projectedRelPath(key string, items []types.KeyToPath) string {
	for _, it := range items {
		if it.Key == key {
			if it.Path != "" {
				return it.Path
			}
			break
		}
	}
	return key
}

// writeConfinedMountFile writes one projected file under root, creating parents
// the same way. root refuses any path that leaves the mount directory (a ".."
// segment or a symlink), so a crafted key/path — or a stored service that was
// never validated — cannot make the runner write elsewhere.
func writeConfinedMountFile(root *os.Root, rel string, data []byte, fileMode, dirMode os.FileMode) error {
	// Drop a leading slash first: filepath.Join treated "/x" as relative to the
	// mount dir on earlier releases, so keep that meaning (os.Root needs a
	// relative path). A ".." that leaves the dir, or a value that is the dir
	// itself, is still refused.
	clean := filepath.Clean(strings.TrimLeft(rel, "/\\"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%q is not inside the mount directory", rel)
	}
	if dir := filepath.Dir(clean); dir != "." {
		if err := root.MkdirAll(dir, dirMode); err != nil {
			return err
		}
	}
	return root.WriteFile(clean, data, fileMode)
}

// decodeIfBase64 attempts to decode s as standard base64 if it looks like base64 content.
// Returns (decoded, true) when decoding is performed, otherwise (nil, false).
func decodeIfBase64(s string) ([]byte, bool) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 0 || len(trimmed)%4 != 0 {
		return nil, false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '=' {
			continue
		}
		return nil, false
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, false
	}
	return decoded, true
}

// prepareConfigmapsMounts creates temporary files and Docker mounts for config mounts
func (m *mountMaterializer) prepareConfigmapsMounts(configMounts []types.ResolvedConfigmapMount) ([]mount.Mount, error) {
	var mounts []mount.Mount

	for _, configMount := range configMounts {
		dirMode := m.configDirMode
		if dirMode == 0 {
			dirMode = 0o755
		}
		fileMode := m.configFileMode
		if fileMode == 0 {
			fileMode = 0o644
		}
		// 0700 outer dir, dirMode inner — same containment as prepareSecretMounts.
		outer, inner, err := newConfinedMountDir(fmt.Sprintf("rune-config-%s-", configMount.Name), dirMode)
		if err != nil {
			return nil, fmt.Errorf("failed to create temp directory for config mount %s: %w", configMount.Name, err)
		}
		// Confine writes to the inner dir (see prepareSecretMounts): a key or path
		// with ".." or a symlink cannot escape, stored services included.
		root, err := os.OpenRoot(inner)
		if err != nil {
			os.RemoveAll(outer)
			return nil, fmt.Errorf("failed to open config mount dir: %w", err)
		}
		for key, value := range configMount.Data {
			rel := projectedRelPath(key, configMount.Items)
			if err := writeConfinedMountFile(root, rel, []byte(value), fileMode, dirMode); err != nil {
				root.Close()
				os.RemoveAll(outer)
				return nil, fmt.Errorf("config mount %q: cannot project key %q to %q inside the mount: %w", configMount.Name, key, rel, err)
			}
		}
		root.Close()

		// Create Docker mount
		dockerMount := mount.Mount{
			Type:        mount.TypeBind,
			Source:      inner,
			Target:      configMount.MountPath,
			ReadOnly:    true,
			BindOptions: &mount.BindOptions{},
		}

		mounts = append(mounts, dockerMount)
	}

	return mounts, nil
}

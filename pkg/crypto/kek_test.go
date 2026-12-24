package crypto

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrGenerateKEK_File_GenerateIfMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.b64")
	key, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile, FilePath: path, GenerateIfMissing: true})
	if err != nil {
		t.Fatalf("LoadOrGenerateKEK: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("expected 32-byte key, got %d", len(key))
	}
	// Ensure file exists and decodes to same key length
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := base64.StdEncoding.DecodeString(string(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(dec) != 32 {
		t.Fatalf("decoded file key length = %d", len(dec))
	}
}

func TestLoadOrGenerateKEK_Env(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	os.Setenv("RUNE_MASTER_KEY", base64.StdEncoding.EncodeToString(key))
	defer os.Unsetenv("RUNE_MASTER_KEY")

	got, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceEnv, EnvVar: "RUNE_MASTER_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 32 {
		t.Fatalf("len=%d", len(got))
	}
}

func TestLoadOrGenerateKEK_FilePermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.b64")

	// Test that generated file has correct permissions
	_, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile, FilePath: path, GenerateIfMissing: true})
	if err != nil {
		t.Fatalf("LoadOrGenerateKEK: %v", err)
	}

	// Check file permissions
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Should be 0600 (owner read/write only)
	expectedMode := os.FileMode(0600)
	if info.Mode().Perm() != expectedMode {
		t.Fatalf("expected file mode %v, got %v", expectedMode, info.Mode().Perm())
	}

	// Verify we can read the key back
	key2, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile, FilePath: path})
	if err != nil {
		t.Fatalf("failed to read back generated key: %v", err)
	}

	if len(key2) != 32 {
		t.Fatalf("read back key length = %d", len(key2))
	}
}

func TestLoadOrGenerateKEK_ThroughLinks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dirs  []string
		links map[string]string
		path  string
		want  string // where the key belongs; "" if none may be created
	}{
		{name: "no link", path: "data/kek", want: "data/kek"},
		{name: "one link", dirs: []string{"keys"}, links: map[string]string{"a": "keys/kek"}, path: "a", want: "keys/kek"},
		{name: "two links", links: map[string]string{"a": "b", "b": "c"}, path: "a", want: "c"},
		{
			name: "relative link in a linked directory", dirs: []string{"var", "var/keys", "disk/rune", "disk/keys"},
			links: map[string]string{"var/rune": "../disk/rune", "disk/rune/kek": "../keys/kek"}, path: "var/rune/kek", want: "disk/keys/kek",
		},
		{
			name: "path through a link and ..", dirs: []string{"var", "disk/rune"},
			links: map[string]string{"var/rune": "../disk/rune"}, path: "var/rune/../kek", want: "disk/kek",
		},
		{name: "missing directory", links: map[string]string{"a": "mnt/kek"}, path: "a"},
		{name: "missing directory behind two links", links: map[string]string{"a": "b", "b": "mnt/kek"}, path: "a"},
		{name: "loop", links: map[string]string{"a": "b", "b": "a"}, path: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := linkTree(t, tc.dirs, tc.links)
			opts := KEKOptions{Source: KEKSourceFile, FilePath: root + "/" + tc.path, GenerateIfMissing: true}
			key, err := LoadOrGenerateKEK(opts)
			if (err == nil) != (tc.want != "") {
				t.Fatalf("LoadOrGenerateKEK: %v", err)
			}
			if got := regularFiles(t, root); got != tc.want {
				t.Errorf("files: %q, want %q", got, tc.want)
			}
			checkLinks(t, root, tc.links)
			if err != nil {
				return
			}
			if got, err := LoadKEK(opts); err != nil || !bytes.Equal(got, key) {
				t.Errorf("the next start doesn't find the key: %v", err)
			}
		})
	}
}

func linkTree(t *testing.T, dirs []string, links map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range links {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func checkLinks(t *testing.T, root string, links map[string]string) {
	t.Helper()
	for link, target := range links {
		if got, _ := os.Readlink(filepath.Join(root, link)); got != target {
			t.Errorf("%s is no longer a link to %s", link, target)
		}
	}
}

func regularFiles(t *testing.T, root string) string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			files = append(files, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(files, " ")
}

func TestLoadOrGenerateKEK_FileNotFound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nonexistent.b64")

	// Should fail when file doesn't exist and GenerateIfMissing is false
	_, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile, FilePath: path})
	if err == nil {
		t.Fatal("expected error when file doesn't exist")
	}
}

func TestLoadOrGenerateKEK_InvalidBase64(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "invalid.b64")

	// Write invalid base64 content
	if err := os.WriteFile(path, []byte("not-base64!"), 0600); err != nil {
		t.Fatal(err)
	}

	// Should fail to decode
	_, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile, FilePath: path})
	if err == nil {
		t.Fatal("expected error with invalid base64")
	}
}

func TestLoadOrGenerateKEK_WrongKeyLength(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wrong-length.b64")

	// Write base64 of 16-byte key (too short)
	shortKey := make([]byte, 16)
	for i := range shortKey {
		shortKey[i] = byte(i)
	}
	b64 := base64.StdEncoding.EncodeToString(shortKey)

	if err := os.WriteFile(path, []byte(b64), 0600); err != nil {
		t.Fatal(err)
	}

	// Should fail due to wrong length
	_, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile, FilePath: path})
	if err == nil {
		t.Fatal("expected error with wrong key length")
	}
}

func TestLoadOrGenerateKEK_Generated(t *testing.T) {
	// Test generated source
	key, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceGenerated})
	if err != nil {
		t.Fatalf("LoadOrGenerateKEK: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("expected 32-byte key, got %d", len(key))
	}
}

func TestLoadOrGenerateKEK_InvalidSource(t *testing.T) {
	// Test invalid source
	_, err := LoadOrGenerateKEK(KEKOptions{Source: "invalid"})
	if err == nil {
		t.Fatal("expected error with invalid source")
	}
}

func TestLoadOrGenerateKEK_MissingRequiredFields(t *testing.T) {
	// Test missing file path
	_, err := LoadOrGenerateKEK(KEKOptions{Source: KEKSourceFile})
	if err == nil {
		t.Fatal("expected error with missing file path")
	}

	// Test missing env var
	_, err = LoadOrGenerateKEK(KEKOptions{Source: KEKSourceEnv})
	if err == nil {
		t.Fatal("expected error with missing env var")
	}
}

// LoadKEK never generates, and reports ErrKEKMissing (not a decode error) when
// the source holds no key — so callers can tell "no key yet" from "bad key".
func TestLoadKEK_FileMissing_ErrKEKMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope.b64")
	if _, err := LoadKEK(KEKOptions{Source: KEKSourceFile, FilePath: path}); !errors.Is(err, ErrKEKMissing) {
		t.Fatalf("missing file: err=%v, want ErrKEKMissing", err)
	}
}

func TestLoadKEK_EnvEmpty_ErrKEKMissing(t *testing.T) {
	t.Setenv("RUNE_MASTER_KEY", "")
	if _, err := LoadKEK(KEKOptions{Source: KEKSourceEnv, EnvVar: "RUNE_MASTER_KEY"}); !errors.Is(err, ErrKEKMissing) {
		t.Fatalf("empty env: err=%v, want ErrKEKMissing", err)
	}
}

func TestLoadKEK_CorruptFile_NotMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	if err := os.WriteFile(path, []byte("not-base64-!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadKEK(KEKOptions{Source: KEKSourceFile, FilePath: path})
	if err == nil {
		t.Fatal("corrupt key must error")
	}
	if errors.Is(err, ErrKEKMissing) {
		t.Fatalf("corrupt key must not be reported as missing: %v", err)
	}
}

func TestLoadKEK_ValidFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	k := make([]byte, 32)
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(k)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadKEK(KEKOptions{Source: KEKSourceFile, FilePath: path})
	if err != nil || len(got) != 32 {
		t.Fatalf("valid file: got %d bytes, err=%v", len(got), err)
	}
}

package crypto

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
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

func TestLoadOrGenerateKEK_WritesOnlyTheKeyFile(t *testing.T) {
	dir := t.TempDir()
	path, target := filepath.Join(dir, "kek.b64"), filepath.Join(dir, "real", "kek.b64")
	if err := os.Symlink(filepath.Join("real", "kek.b64"), path); err != nil {
		t.Fatal(err)
	}
	opts := KEKOptions{Source: KEKSourceFile, FilePath: path, GenerateIfMissing: true}

	// The link's directory may be a disk that isn't mounted: no key elsewhere.
	if _, err := LoadOrGenerateKEK(opts); err == nil {
		t.Fatal("generated a key although the link's directory is missing")
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link is gone: %v, %v", fi, err)
	}

	if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := LoadOrGenerateKEK(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := LoadKEK(KEKOptions{Source: KEKSourceFile, FilePath: target}); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the link's target doesn't hold the key: %v", err)
	}
	for d, want := range map[string]int{dir: 2, filepath.Dir(target): 1} {
		if files, err := os.ReadDir(d); err != nil || len(files) != want {
			t.Errorf("%s holds %v, %v", d, files, err)
		}
	}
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

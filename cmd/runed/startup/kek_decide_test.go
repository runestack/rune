package startup

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

func keyBytes(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

func fileKeyConfig(path string) *config.Config {
	cfg := config.Default()
	cfg.Secret.Encryption.KEK.Source = "file"
	cfg.Secret.Encryption.KEK.File = path
	return cfg
}

func writeKeyFile(t *testing.T, path string, b byte) {
	t.Helper()
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(keyBytes(b))), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
}

func seedSecret(t *testing.T, st store.Store, key []byte, ns, name string) {
	t.Helper()
	r := repos.NewSecretRepo(st, repos.WithKEKBytes(key),
		repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	if err := r.Create(context.Background(), &types.Secret{Name: name, Namespace: ns, Data: map[string]string{"k": "v"}}); err != nil {
		t.Fatalf("seed secret: %v", err)
	}
}

// Empty store, file source, no key yet: generate one and start usable — first
// installs must still come up.
func TestDecideSecretKey_EmptyStore_GeneratesKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	key, usable, reason := decideSecretKey(context.Background(), store.NewTestStore(), fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if !usable {
		t.Fatalf("empty store: usable=false reason=%q, want usable", reason)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("key file not generated: %v", err)
	}
	if len(key) != 32 {
		t.Fatalf("generated key must be returned for the store to share, got %d bytes", len(key))
	}
}

func TestDecideSecretKey_CorrectKey_Usable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	writeKeyFile(t, path, 0xA)
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "s")
	key, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if !usable {
		t.Fatalf("correct key: usable=false reason=%q", reason)
	}
	if len(key) != 32 {
		t.Fatalf("the validated key must be returned, got %d bytes", len(key))
	}
}

func TestDecideSecretKey_WrongKey_Unusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "s") // written under A
	writeKeyFile(t, path, 0xB)                       // config points at B
	_, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if usable {
		t.Fatal("wrong key: usable=true, want unusable")
	}
	if !strings.Contains(reason, "doesn't fit the stored secrets") {
		t.Fatalf("reason=%q, want mention the key doesn't fit", reason)
	}
	// The key location stays out of the broadly-readable reason.
	if strings.Contains(reason, path) {
		t.Fatalf("reason leaks the key path: %q", reason)
	}
}

func TestDecideSecretKey_MissingKeyWithSecrets_Unusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64") // never written
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "s")
	_, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if usable {
		t.Fatal("missing key with secrets: usable=true, want unusable")
	}
	if !strings.Contains(reason, "missing") {
		t.Fatalf("reason=%q, want mention that the key is missing", reason)
	}
	if strings.Contains(reason, path) {
		t.Fatalf("reason leaks the key path: %q", reason)
	}
}

func TestDecideSecretKey_EnvMissing_NoSecrets_Unusable(t *testing.T) {
	cfg := config.Default()
	cfg.Secret.Encryption.KEK.Source = "env"
	cfg.Secret.Encryption.KEK.File = ""
	t.Setenv("RUNE_MASTER_KEY", "")
	_, usable, reason := decideSecretKey(context.Background(), store.NewTestStore(), cfg, &store.SecretKeyGate{}, log.NewTestLogger())
	if usable {
		t.Fatal("env source, empty var: usable=true, want unusable")
	}
	if !strings.Contains(reason, "RUNE_MASTER_KEY") {
		t.Fatalf("reason=%q, want mention of the env var", reason)
	}
}

func TestDecideSecretKey_GeneratedSource_Usable(t *testing.T) {
	cfg := config.Default()
	cfg.Secret.Encryption.KEK.Source = "generated"
	key, usable, _ := decideSecretKey(context.Background(), store.NewTestStore(), cfg, &store.SecretKeyGate{}, log.NewTestLogger())
	if !usable {
		t.Fatal("generated source should be usable (ephemeral by design)")
	}
	if len(key) != 32 {
		t.Fatalf("generated source must return the ephemeral key for all repos to share, got %d bytes", len(key))
	}
}

// The verdict must actually reach the subsystems: once applied to the gate, a
// repo built from the store refuses reads and writes, and no key is quietly
// made afterward.
func TestDecideSecretKey_VerdictReachesRepo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "s")
	writeKeyFile(t, path, 0xB)

	gate := &store.SecretKeyGate{}
	_, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), gate, log.NewTestLogger())
	gate.Set(usable, reason)

	r := repos.NewSecretRepo(st, repos.WithKEKBytes(keyBytes(0xB)), repos.WithKEKGate(gate),
		repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	err := r.Create(context.Background(), &types.Secret{Name: "n", Namespace: "default", Data: map[string]string{"k": "v"}})
	if !errors.Is(err, repos.ErrKeyUnusable) {
		t.Fatalf("repo Create after unusable verdict = %v, want ErrKeyUnusable", err)
	}
}

// A present but corrupt key (bad base64 / wrong length) with secrets stored is
// unusable, and the reason says the key could not be read — distinct from the
// wrong-key verdict.
func TestDecideSecretKey_CorruptKeyWithSecrets_Unusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "s")
	if err := os.WriteFile(path, []byte("not-valid-base64-!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if usable {
		t.Fatal("corrupt key with secrets: usable=true, want unusable")
	}
	if !strings.Contains(reason, "can't be read") {
		t.Fatalf("reason=%q, want it to say the key can't be read", reason)
	}
	if strings.Contains(reason, path) {
		t.Fatalf("reason leaks the key path: %q", reason)
	}
}

// listAllFailStore is a store whose ListAll always errors, to exercise the
// store-read-failure path.
type listAllFailStore struct {
	store.Store
	err error
}

func (s listAllFailStore) ListAll(context.Context, types.ResourceType, interface{}) error {
	return s.err
}

// A store that cannot be read is treated as unusable (fail closed), not usable,
// so a transient store problem never lets writes land under an unverified key.
func TestDecideSecretKey_StoreError_Unusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	writeKeyFile(t, path, 0xA)
	st := listAllFailStore{Store: store.NewTestStore(), err: errors.New("store unavailable")}
	_, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if usable {
		t.Fatal("store read error: usable=true, want unusable (fail closed)")
	}
	if !strings.Contains(reason, "could not read stored secrets") {
		t.Fatalf("reason=%q, want it to name the store read failure", reason)
	}
}

// A single damaged record (one that won't deserialize) must not block every
// secret at startup: with sound secrets present the key is still usable, the way
// dev behaved before the gate, where the good ones kept working.
func TestDecideSecretKey_DamagedRecordAmongGood_Usable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	writeKeyFile(t, path, 0xA)
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "good")
	if err := st.Create(context.Background(), types.ResourceTypeSecret, "default", "damaged", map[string]any{
		"namespace": "default", "name": "damaged", "version": "not-an-int",
	}); err != nil {
		t.Fatalf("plant damaged record: %v", err)
	}
	key, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if !usable {
		t.Fatalf("damaged record among good: usable=false reason=%q, want usable", reason)
	}
	if key == nil {
		t.Fatal("a usable verdict must return the key")
	}
}

// The key validated at startup, once set on the store, is the key every repo
// built from that store uses — without re-reading the key file.
func TestSetKEKBytes_SharesKeyWithRepos(t *testing.T) {
	st := store.NewTestStore()
	seedSecret(t, st, keyBytes(0xA), "default", "s") // written under A
	st.SetKEKBytes(keyBytes(0xA))                    // hand A to the store

	r := repos.NewSecretRepo(st, repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	got, err := r.Get(context.Background(), "default", "s")
	if err != nil {
		t.Fatalf("a repo with no explicit key must use the store's KEKBytes: %v", err)
	}
	if got.Data["k"] != "v" {
		t.Fatalf("decrypt mismatch: %+v", got.Data)
	}
}

// When every stored record is damaged (none merely written under another key),
// the key is not at fault: the reason must point at the store, not tell the
// operator to restore a different key.
func TestDecideSecretKey_AllRecordsDamaged_BlamesStoreNotKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	writeKeyFile(t, path, 0xA)
	st := store.NewTestStore()
	for _, n := range []string{"a", "b"} {
		if err := st.Create(context.Background(), types.ResourceTypeSecret, "default", n, map[string]any{
			"namespace": "default", "name": n, "version": "not-an-int",
		}); err != nil {
			t.Fatalf("plant damaged record: %v", err)
		}
	}
	_, usable, reason := decideSecretKey(context.Background(), st, fileKeyConfig(path), &store.SecretKeyGate{}, log.NewTestLogger())
	if usable {
		t.Fatal("an all-damaged store must be unusable")
	}
	if strings.Contains(reason, "doesn't fit") || strings.Contains(reason, "correct key") {
		t.Fatalf("reason wrongly blames the key: %q", reason)
	}
	if !strings.Contains(reason, "damaged") {
		t.Fatalf("reason should name the damaged records: %q", reason)
	}
}

// spyStore records whether SetKEKBytes was called, so the startup wiring test
// can catch its removal.
type spyStore struct {
	store.Store
	kekSet bool
}

func (s *spyStore) SetKEKBytes(k []byte) {
	s.kekSet = true
	s.Store.SetKEKBytes(k)
}

// secretKeyStartup is the block that makes the gate real: with a usable key it
// sets the gate usable, hands the key to the store, and bootstraps registries.
func TestSecretKeyStartup_UsableSetsKeyAndBootstraps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kek.b64")
	writeKeyFile(t, path, 0xA)
	st := &spyStore{Store: store.NewTestStore()} // empty store + key present = usable
	gate := &store.SecretKeyGate{}
	bootstrapped := false

	err := secretKeyStartup(context.Background(), st, fileKeyConfig(path), gate, log.NewTestLogger(),
		func() error { bootstrapped = true; return nil })
	if err != nil {
		t.Fatalf("startup: %v", err)
	}
	if gate.Blocked() != "" {
		t.Fatalf("gate should be usable, got %q", gate.Blocked())
	}
	if !st.kekSet {
		t.Fatal("SetKEKBytes was not called for a usable key")
	}
	if !bootstrapped {
		t.Fatal("registries were not bootstrapped for a usable key")
	}
}

// With a missing key and secrets present the key is unusable: the gate blocks,
// no key is set on the store, and registries are not bootstrapped — but startup
// does not error (the daemon still serves).
func TestSecretKeyStartup_BlockedSkipsKeyAndRegistries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.b64") // never written => key missing
	st := &spyStore{Store: store.NewTestStore()}
	seedSecret(t, st.Store, keyBytes(0xA), "default", "s") // a secret exists
	gate := &store.SecretKeyGate{}
	bootstrapped := false

	err := secretKeyStartup(context.Background(), st, fileKeyConfig(path), gate, log.NewTestLogger(),
		func() error { bootstrapped = true; return nil })
	if err != nil {
		t.Fatalf("a blocked key must not error: %v", err)
	}
	if gate.Blocked() == "" {
		t.Fatal("gate should be blocked for a missing key with secrets present")
	}
	if st.kekSet {
		t.Fatal("SetKEKBytes must not be called while blocked")
	}
	if bootstrapped {
		t.Fatal("registries must not be bootstrapped while blocked")
	}
}

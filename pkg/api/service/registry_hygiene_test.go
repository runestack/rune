package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
)

func kekStore(t *testing.T) *store.TestStore {
	t.Helper()
	return store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes:     []byte("0123456789abcdef0123456789abcdef"),
		SecretLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
}

func seedSecret(t *testing.T, st store.Store, ns, name string, data map[string]string) {
	t.Helper()
	if err := repos.NewSecretRepo(st).Create(context.Background(), &types.Secret{
		Name: name, Namespace: ns, Type: "static", Data: data,
	}); err != nil {
		t.Fatalf("seed secret %s/%s: %v", ns, name, err)
	}
}

// runefileText returns the whole docker.registries config as a string, for
// asserting that a particular credential value is or is not present on disk.
func runefileText(t *testing.T) string {
	t.Helper()
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	return fmt.Sprintf("%v", regs)
}

func authOfName(t *testing.T, name string) map[string]any {
	t.Helper()
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	for _, r := range regs {
		if asString(r["name"]) == name {
			return normalizeAuthMap(mapOf(r["auth"]))
		}
	}
	t.Fatalf("registry %q not found in runefile", name)
	return nil
}

// BootstrapAuth must never resolve a fromSecret reference or expand an ${ENV}
// placeholder and write the result back to the runefile: that is exactly how a
// credential lands in plaintext on disk. It may only copy inline bootstrap data
// into the encrypted secret store (the inline data stays in the runefile).
func TestBootstrapAuth_NeverWritesResolvedCredsToRunefile(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	// A secret that exists only in the store; its value must never reach disk.
	seedSecret(t, st, "system", "ghcr-creds", map[string]string{"username": "u", "password": "secret-store-only-pw"})
	t.Setenv("REG_PW", "env-expanded-pw")

	viper.Set("docker.registries", []map[string]any{
		{"name": "ghcr", "registry": "ghcr.io", "auth": map[string]any{"type": "basic", "fromSecret": "ghcr-creds"}},
		{"name": "env", "registry": "env.example.com", "auth": map[string]any{"type": "basic", "username": "alice", "password": "${REG_PW}"}},
		{"name": "boot", "registry": "boot.example.com", "auth": map[string]any{"fromSecret": "made-secret", "bootstrap": true, "data": map[string]any{"password": "boot-data-pw"}}},
	})

	if _, err := svc.BootstrapAuth(ctx, &generated.BootstrapAuthRequest{All: true}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	rf := runefileText(t)
	if strings.Contains(rf, "secret-store-only-pw") {
		t.Fatal("resolved fromSecret credential was written to the runefile")
	}
	if strings.Contains(rf, "env-expanded-pw") {
		t.Fatal("expanded ${ENV} credential was written to the runefile")
	}
	// The ${ENV} placeholder stays literal (resolved in memory at pull time).
	if got := asString(authOfName(t, "env")["password"]); got != "${REG_PW}" {
		t.Fatalf("env entry password = %q, want the literal placeholder", got)
	}
	// The fromSecret reference is still a reference, not resolved creds.
	ghcr := authOfName(t, "ghcr")
	if asString(ghcr["fromSecret"]) != "ghcr-creds" {
		t.Fatal("fromSecret reference was lost")
	}
	if ghcr["username"] != nil || ghcr["password"] != nil {
		t.Fatalf("fromSecret entry gained resolved inline creds: %v", ghcr)
	}
	// The bootstrap entry's inline data was moved into the secret store.
	sec, err := repos.NewSecretRepo(st).Get(ctx, "system", "made-secret")
	if err != nil {
		t.Fatalf("bootstrap must create the referenced secret: %v", err)
	}
	if sec.Data["password"] != "boot-data-pw" {
		t.Fatalf("bootstrapped secret data = %v", sec.Data)
	}
}

// Viper lowercases keys it loads from the runefile (fromSecret -> fromsecret),
// so a fromSecret entry read from disk must still be recognised by the read RPCs
// and resolved by the puller. Loads a real TOML runefile to reproduce the casing.
func TestRegistryRead_RecognisesFileLoadedFromSecret(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.SetConfigType("toml")
	toml := `[[docker.registries]]
name = "ghcr"
registry = "ghcr.io"
[docker.registries.auth]
fromSecret = "ghcr-creds"
`
	if err := viper.ReadConfig(strings.NewReader(toml)); err != nil {
		t.Fatalf("read config: %v", err)
	}
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()

	gr, err := svc.GetRegistry(ctx, &generated.GetRegistryRequest{Name: "ghcr"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if gr.GetRegistry().GetAuth().GetFromSecret() != "ghcr-creds" {
		t.Fatalf("file-loaded fromSecret not read back: %+v", gr.GetRegistry().GetAuth())
	}
	st, err := svc.RegistriesStatus(ctx, &generated.RegistriesStatusRequest{})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(st.GetRegistries()) != 1 || !st.GetRegistries()[0].GetAuthConfigured() {
		t.Fatalf("file-loaded fromSecret entry reported unconfigured: %+v", st.GetRegistries())
	}
}

// Rotating credentials on a fromSecret entry must switch it to the new inline
// credential, not store the new value in plaintext beside the fromSecret (where
// the puller ignores it and the secret still wins).
func TestUpdateRegistry_RotationOnFromSecretSwitchesToInline(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "ghcr-creds", map[string]string{"username": "u", "password": "p"})
	viper.Set("docker.registries", []map[string]any{
		{"name": "ghcr", "registry": "ghcr.io", "auth": map[string]any{"type": "basic", "fromSecret": "ghcr-creds"}},
	})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "ghcr", Registry: "ghcr.io",
		Auth: &generated.RegistryAuthConfig{Type: "basic", Username: "alice", Password: "rotated-pw"},
	}}); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	auth := authOfName(t, "ghcr")
	if auth["fromSecret"] != nil {
		t.Fatalf("fromSecret must be dropped when switching to inline creds: %v", auth)
	}
	if asString(auth["password"]) != "rotated-pw" || asString(auth["username"]) != "alice" {
		t.Fatalf("rotated inline credential not applied: %v", auth)
	}
}

// Switching an inline entry to a fromSecret reference must drop the plaintext
// inline credential, not leave it in the runefile beside the reference.
func TestUpdateRegistry_SwitchToFromSecretDropsPlaintext(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "ghcr-creds", map[string]string{"username": "u", "password": "p"})
	viper.Set("docker.registries", []map[string]any{
		{"name": "ghcr", "registry": "ghcr.io", "auth": map[string]any{"type": "basic", "username": "alice", "password": "plaintext-pw"}},
	})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "ghcr", Registry: "ghcr.io",
		Auth: &generated.RegistryAuthConfig{FromSecret: "ghcr-creds"},
	}}); err != nil {
		t.Fatalf("switch to fromSecret: %v", err)
	}

	if strings.Contains(runefileText(t), "plaintext-pw") {
		t.Fatal("inline plaintext credential left in the runefile after switching to fromSecret")
	}
	auth := authOfName(t, "ghcr")
	if asString(auth["fromSecret"]) != "ghcr-creds" || auth["password"] != nil || auth["username"] != nil {
		t.Fatalf("entry not cleanly switched to fromSecret: %v", auth)
	}
}

// Switching an inline basic entry to token auth must keep only the token, not
// leave the old username/password beside it.
func TestUpdateRegistry_SwitchBasicToToken(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.Set("docker.registries", []map[string]any{
		{"name": "reg", "registry": "reg.example.com", "auth": map[string]any{"type": "basic", "username": "alice", "password": "pw"}},
	})
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()

	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "reg", Registry: "reg.example.com",
		Auth: &generated.RegistryAuthConfig{Type: "token", Token: "tok-123"},
	}}); err != nil {
		t.Fatalf("switch to token: %v", err)
	}

	auth := authOfName(t, "reg")
	if asString(auth["type"]) != "token" || asString(auth["token"]) != "tok-123" {
		t.Fatalf("token not applied: %v", auth)
	}
	if auth["username"] != nil || auth["password"] != nil {
		t.Fatalf("basic credential left after switching to token: %v", auth)
	}
}

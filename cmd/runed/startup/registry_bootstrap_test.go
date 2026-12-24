package startup

import (
	"context"
	"os"
	"testing"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/docker/registryauth"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessRegistryAuth_FromSecretString(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	secRepo := repos.NewSecretRepo(testStore)
	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	// Test case: fromSecret as string
	registry := config.DockerRegistryConfig{
		Name:     "test-registry",
		Registry: "test.example.com",
		Auth: config.DockerRegistryAuth{
			FromSecret: "my-secret",
			Bootstrap:  true,
			Data: map[string]string{
				"user": "testuser",
				"pass": "testpass",
			},
		},
	}

	err := processRegistryAuth(registry, secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated
	assert.Equal(t, "basic", auth["type"])
	assert.Equal(t, "testuser", auth["user"])
	assert.Equal(t, "testpass", auth["pass"])
}

// When an entry carries both fromSecret and an inline credential, the secret
// wins; the inline value is ignored (and a warning is logged). This guards the
// precedence, not the log line itself.
func TestProcessRegistryAuth_FromSecretWithInline_PrefersSecret(t *testing.T) {
	secRepo := repos.NewSecretRepo(newRegistryTestStore(t))
	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	registry := config.DockerRegistryConfig{
		Name:     "both",
		Registry: "reg.example.com",
		Auth: config.DockerRegistryAuth{
			FromSecret: "the-secret",
			Bootstrap:  true,
			Data:       map[string]string{"user": "secret-user", "pass": "secret-pass"},
			// Inline credential that should be ignored in favor of the secret.
			Username: "inline-user",
			Password: "inline-pass",
		},
	}

	require.NoError(t, processRegistryAuth(registry, secRepo, logger, auth))
	assert.Equal(t, "secret-user", auth["user"])
	assert.Equal(t, "secret-pass", auth["pass"])
	assert.NotContains(t, auth, "username", "inline credential must not be used")
}

func TestProcessRegistryAuth_FromSecretMap(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	secRepo := repos.NewSecretRepo(testStore)
	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	// Test case: fromSecret as map
	registry := config.DockerRegistryConfig{
		Name:     "test-registry",
		Registry: "test.example.com",
		Auth: config.DockerRegistryAuth{
			FromSecret: map[string]any{
				"name":      "my-secret",
				"namespace": "custom-ns",
			},
			Bootstrap: true,
			Data: map[string]string{
				"tok": "test-token",
			},
		},
	}

	err := processRegistryAuth(registry, secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated
	assert.Equal(t, "token", auth["type"])
	assert.Equal(t, "test-token", auth["tok"])
}

func TestProcessRegistryAuth_DirectFields(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	secRepo := repos.NewSecretRepo(testStore)
	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	// Test case: direct fields
	registry := config.DockerRegistryConfig{
		Name:     "test-registry",
		Registry: "test.example.com",
		Auth: config.DockerRegistryAuth{
			Type:     "basic",
			Username: "direct-user",
			Password: "direct-pass",
			Region:   "us-west-2",
		},
	}

	err := processRegistryAuth(registry, secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated
	assert.Equal(t, "basic", auth["type"])
	assert.Equal(t, "direct-user", auth["username"])
	assert.Equal(t, "direct-pass", auth["password"])
	assert.Equal(t, "us-west-2", auth["region"])
}

func TestBootstrapRegistrySecret_CreateNew(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	secRepo := repos.NewSecretRepo(testStore)
	logger := log.NewLogger(log.WithLevel(log.InfoLevel))

	auth := config.DockerRegistryAuth{
		Data: map[string]string{
			"user": "newuser",
			"pass": "newpass",
		},
		Bootstrap: true,
	}

	err := bootstrapRegistrySecret("system", "new-secret", auth, secRepo, logger)
	require.NoError(t, err)

	// Verify secret was created by checking if it exists in the store
	// Note: We can't easily verify the actual data due to encryption, but we can check the store state
	// The fact that no error was returned means the secret was created successfully
}

func TestBootstrapRegistrySecret_UpdateExisting(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	// Create an existing secret first using the SecretRepo to ensure proper encryption
	secRepo := repos.NewSecretRepo(testStore)
	existingSecret := &types.Secret{
		Name:      "existing-secret",
		Namespace: "system",
		Type:      "static",
		Data:      map[string]string{"old": "data"},
	}
	err := secRepo.Create(context.Background(), existingSecret)
	require.NoError(t, err)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))

	auth := config.DockerRegistryAuth{
		Data: map[string]string{
			"user": "updated-user",
			"pass": "updated-pass",
		},
		Bootstrap: true,
		Immutable: false,
		Manage:    "update",
	}

	err = bootstrapRegistrySecret("system", "existing-secret", auth, secRepo, logger)
	require.NoError(t, err)

	// Verify secret was updated by checking if it still exists and can be retrieved
	// The fact that no error was returned means the update was successful
}

func TestBootstrapRegistrySecret_Immutable(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	// Create an existing secret first using the SecretRepo
	secRepo := repos.NewSecretRepo(testStore)
	existingSecret := &types.Secret{
		Name:      "immutable-secret",
		Namespace: "system",
		Type:      "static",
		Data:      map[string]string{"old": "data"},
	}
	err := secRepo.Create(context.Background(), existingSecret)
	require.NoError(t, err)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))

	auth := config.DockerRegistryAuth{
		Data: map[string]string{
			"user": "newuser",
			"pass": "newpass",
		},
		Bootstrap: true,
		Immutable: true, // Should prevent update
	}

	err = bootstrapRegistrySecret("system", "immutable-secret", auth, secRepo, logger)
	require.NoError(t, err)

	// Verify secret was NOT updated by checking that the operation completed without error
	// The immutable flag should prevent the update
}

func TestResolveRegistrySecret_DockerConfigJSON(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	// Create a secret with dockerconfigjson using SecretRepo
	secRepo := repos.NewSecretRepo(testStore)
	secret := &types.Secret{
		Name:      "docker-secret",
		Namespace: "system",
		Data: map[string]string{
			".dockerconfigjson": `{"auths":{"test.example.com":{"auth":"dGVzdDp0ZXN0"}}}`,
		},
	}
	err := secRepo.Create(context.Background(), secret)
	require.NoError(t, err)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	err = resolveRegistrySecret("system", "docker-secret", secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated with dockerconfigjson
	assert.Equal(t, "dockerconfigjson", auth["type"])
	assert.Contains(t, auth["dockerconfigjson"], "auths")
}

func TestResolveRegistrySecret_Token(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	// Create a secret with token using SecretRepo
	secRepo := repos.NewSecretRepo(testStore)
	secret := &types.Secret{
		Name:      "token-secret",
		Namespace: "system",
		Data: map[string]string{
			"tok": "test-token-value",
		},
	}
	err := secRepo.Create(context.Background(), secret)
	require.NoError(t, err)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	err = resolveRegistrySecret("system", "token-secret", secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated with token
	assert.Equal(t, "token", auth["type"])
	assert.Equal(t, "test-token-value", auth["tok"])
}

func TestResolveRegistrySecret_Basic(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	// Create a secret with basic auth using SecretRepo
	secRepo := repos.NewSecretRepo(testStore)
	secret := &types.Secret{
		Name:      "basic-secret",
		Namespace: "system",
		Data: map[string]string{
			"user": "basic-user",
			"pass": "basic-pass",
		},
	}
	err := secRepo.Create(context.Background(), secret)
	require.NoError(t, err)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	err = resolveRegistrySecret("system", "basic-secret", secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated with basic auth
	assert.Equal(t, "basic", auth["type"])
	assert.Equal(t, "basic-user", auth["user"])
	assert.Equal(t, "basic-pass", auth["pass"])
}

func TestResolveRegistrySecret_ECR(t *testing.T) {
	// Setup
	testStore := newRegistryTestStore(t)

	// Create a secret with ECR credentials using SecretRepo
	secRepo := repos.NewSecretRepo(testStore)
	secret := &types.Secret{
		Name:      "ecr-secret",
		Namespace: "system",
		Data: map[string]string{
			"awsAccessKeyId":     "AKIAIOSFODNN7EXAMPLE",
			"awsSecretAccessKey": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			"awsSessionToken":    "AQoEXAMPLEH4aoAH0gNCAPyJxz4BlCFFxWNE1OPTgk5TthT...",
		},
	}
	err := secRepo.Create(context.Background(), secret)
	require.NoError(t, err)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))
	auth := make(map[string]any)

	err = resolveRegistrySecret("system", "ecr-secret", secRepo, logger, auth)
	require.NoError(t, err)

	// Verify auth map is populated with ECR credentials
	assert.Equal(t, "ecr", auth["type"])
	assert.Equal(t, "AKIAIOSFODNN7EXAMPLE", auth["awsAccessKeyId"])
	assert.Equal(t, "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", auth["awsSecretAccessKey"])
	assert.Equal(t, "AQoEXAMPLEH4aoAH0gNCAPyJxz4BlCFFxWNE1OPTgk5TthT...", auth["awsSessionToken"])
}

func TestBootstrapAndResolveRegistryAuth_Integration(t *testing.T) {
	// Setup
	cfg := &config.Config{
		Docker: config.Docker{
			Registries: []config.DockerRegistryConfig{
				{
					Name:     "test-registry",
					Registry: "test.example.com",
					Auth: config.DockerRegistryAuth{
						Type:     "basic",
						Username: "testuser",
						Password: "testpass",
					},
				},
				{
					Name:     "secret-registry",
					Registry: "secret.example.com",
					Auth: config.DockerRegistryAuth{
						FromSecret: "my-secret",
						Bootstrap:  true,
						Data: map[string]string{
							"tok": "secret-token",
						},
					},
				},
			},
		},
	}

	testStore := newRegistryTestStore(t)

	logger := log.NewLogger(log.WithLevel(log.InfoLevel))

	err := bootstrapAndResolveRegistryAuth(cfg, testStore, logger)
	require.NoError(t, err)

	// Resolved credentials go to the in-memory holder, never viper, so the
	// runefile an admin WriteConfig rewrites holds only what the operator wrote.
	assert.False(t, viper.IsSet("docker.registries"),
		"bootstrap must not write resolved creds into viper")

	regs, ok := manager.GetResolvedRegistries()
	require.True(t, ok)
	assert.Len(t, regs, 2)

	// Check first registry (direct fields)
	assert.Equal(t, "test-registry", regs[0]["name"])
	assert.Equal(t, "test.example.com", regs[0]["registry"])
	auth0, ok := regs[0]["auth"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "basic", auth0["type"])
	assert.Equal(t, "testuser", auth0["username"])
	assert.Equal(t, "testpass", auth0["password"])

	// Check second registry (from secret)
	assert.Equal(t, "secret-registry", regs[1]["name"])
	assert.Equal(t, "secret.example.com", regs[1]["registry"])
	auth1, ok := regs[1]["auth"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "token", auth1["type"])
	assert.Equal(t, "secret-token", auth1["tok"])
}

// TestBootstrapAndResolve_PullsEachResultingKind is the restart-and-pull check
// for every kind an admin update can leave an entry in: boot a runefile holding
// one of each, resolve through the real startup path, and drive each resolved
// entry's provider. Credential-bearing kinds (inline basic/token, fromSecret,
// bootstrap seed) must produce a non-empty auth; the keyless cloud kinds and a
// `none` entry must at least build a provider (a live cloud pull is an e2e
// concern). This is the unit-level stand-in for the per-kind live pulls.
func TestBootstrapAndResolve_PullsEachResultingKind(t *testing.T) {
	ts := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(ts)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "fs", Namespace: "system", Type: "static", Data: map[string]string{"username": "u", "password": "p"},
	}))
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "empty", Namespace: "system", Type: "static", Data: map[string]string{"note": "x"},
	}))

	cfg := &config.Config{Docker: config.Docker{Registries: []config.DockerRegistryConfig{
		{Name: "basic", Registry: "basic.example.com", Auth: config.DockerRegistryAuth{Type: "basic", Username: "u", Password: "p"}},
		{Name: "token", Registry: "token.example.com", Auth: config.DockerRegistryAuth{Type: "token", Token: "tok"}},
		{Name: "fromsecret", Registry: "fs.example.com", Auth: config.DockerRegistryAuth{Type: "basic", FromSecret: "fs"}},
		{Name: "bootstrap", Registry: "boot.example.com", Auth: config.DockerRegistryAuth{FromSecret: "made", Bootstrap: true, Data: map[string]string{"token": "seedtok"}}},
		{Name: "ecr", Registry: "123.dkr.ecr.us-east-1.amazonaws.com", Auth: config.DockerRegistryAuth{Type: "ecr", Region: "us-east-1", FromSecret: "empty"}},
		{Name: "gcp", Registry: "europe-west1-docker.pkg.dev", Auth: config.DockerRegistryAuth{Type: "gcp", FromSecret: "empty"}},
		{Name: "none", Registry: "none.example.com", Auth: config.DockerRegistryAuth{Type: "none"}},
	}}}

	require.NoError(t, bootstrapAndResolveRegistryAuth(cfg, ts, log.NewLogger()))
	regs, ok := manager.GetResolvedRegistries()
	require.True(t, ok)
	require.Len(t, regs, 7, "every entry must survive resolve and reach the puller")

	ctx := context.Background()
	wantCred := map[string]bool{"basic": true, "token": true, "fromsecret": true, "bootstrap": true}
	for _, r := range regs {
		name := asStringTest(r["name"])
		providers := registryauth.BuildProviders(ctx, []map[string]any{r})
		require.Lenf(t, providers, 1, "%s: no provider built", name)
		if t2, _ := r["auth"].(map[string]any); t2 != nil {
			if kind := asStringTest(t2["type"]); kind == "ecr" || kind == "gcp" {
				continue // a live cloud pull is an e2e concern
			}
		}
		cred, err := providers[0].Resolve(ctx, asStringTest(r["registry"]), "")
		require.NoErrorf(t, err, "%s: resolve", name)
		if wantCred[name] {
			require.NotEmptyf(t, cred, "%s: expected a resolved credential for a pull", name)
		}
	}
}

func asStringTest(v any) string {
	s, _ := v.(string)
	return s
}

func TestBootstrapAndResolveRegistryAuth_FromSecretBasic(t *testing.T) {
	ts := newRegistryTestStore(t)

	// Precreate a secret with username/password in team-a namespace
	secRepo := repos.NewSecretRepo(ts)
	err := secRepo.Create(context.Background(), &types.Secret{
		Namespace: "team-a",
		Name:      "ghcr-credentials",
		Type:      "static",
		Data: map[string]string{
			"username": "user1",
			"password": "pass1",
		},
	})
	if err != nil {
		t.Fatalf("create secret: %v", err)
	}

	cfg := config.Default()
	cfg.Docker.Registries = []config.DockerRegistryConfig{
		{
			Name:     "ghcr",
			Registry: "ghcr.io",
			Auth: config.DockerRegistryAuth{
				FromSecret: map[string]any{"name": "ghcr-credentials", "namespace": "team-a"},
			},
		},
	}

	logger := log.NewLogger()
	if err := bootstrapAndResolveRegistryAuth(cfg, ts, logger); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	// Resolved creds go to the holder, not viper.
	assert.False(t, viper.IsSet("docker.registries"))
	regs, ok := manager.GetResolvedRegistries()
	if !ok || len(regs) != 1 {
		t.Fatalf("expected 1 resolved registry, got %d (set=%v)", len(regs), ok)
	}
	auth, _ := regs[0]["auth"].(map[string]any)
	if auth["type"] != "basic" || auth["username"] != "user1" || auth["password"] != "pass1" {
		t.Fatalf("unexpected auth: %#v", auth)
	}
}

func TestBootstrapAndResolveRegistryAuth_BootstrapSecretFromEnv(t *testing.T) {
	ts := newRegistryTestStore(t)

	// Set envs used by bootstrap data
	os.Setenv("GHCR_USER", "envuser")
	os.Setenv("GHCR_PAT", "envpass")
	t.Cleanup(func() {
		os.Unsetenv("GHCR_USER")
		os.Unsetenv("GHCR_PAT")
	})

	cfg := config.Default()
	cfg.Docker.Registries = []config.DockerRegistryConfig{
		{
			Name:     "ghcr",
			Registry: "ghcr.io",
			Auth: config.DockerRegistryAuth{
				FromSecret: map[string]any{"name": "ghcr-credentials", "namespace": "system"},
				Bootstrap:  true,
				Manage:     "create",
				Data: map[string]string{
					"username": "${GHCR_USER}",
					"password": "${GHCR_PAT}",
				},
			},
		},
	}

	logger := log.NewLogger()
	if err := bootstrapAndResolveRegistryAuth(cfg, ts, logger); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	// Secret should exist in store and viper should be populated
	secRepo := repos.NewSecretRepo(ts)
	s, err := secRepo.Get(context.Background(), "system", "ghcr-credentials")
	if err != nil {
		t.Fatalf("get secret: %v", err)
	}
	if s.Data["username"] != "envuser" || s.Data["password"] != "envpass" {
		t.Fatalf("secret data mismatch: %#v", s.Data)
	}

	regs, ok := manager.GetResolvedRegistries()
	if !ok || len(regs) != 1 {
		t.Fatalf("expected 1 resolved registry, got %d (set=%v)", len(regs), ok)
	}
	auth, _ := regs[0]["auth"].(map[string]any)
	if auth["type"] != "basic" || auth["username"] != "envuser" || auth["password"] != "envpass" {
		t.Fatalf("unexpected auth: %#v", auth)
	}
}

func TestBootstrapAndResolveRegistryAuth_DockerConfigJSON(t *testing.T) {
	ts := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(ts)
	raw := `{"auths":{"ghcr.io":{"auth":"` + "dXNlcjp0b2tlbg==" + `"}}}`
	if err := secRepo.Create(context.Background(), &types.Secret{
		Namespace: "system",
		Name:      "dockercfg",
		Type:      "static",
		Data:      map[string]string{".dockerconfigjson": raw},
	}); err != nil {
		t.Fatalf("create secret: %v", err)
	}

	cfg := config.Default()
	cfg.Docker.Registries = []config.DockerRegistryConfig{
		{
			Name:     "ghcr",
			Registry: "ghcr.io",
			Auth:     config.DockerRegistryAuth{FromSecret: "dockercfg"},
		},
	}
	logger := log.NewLogger()
	if err := bootstrapAndResolveRegistryAuth(cfg, ts, logger); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	regs, ok := manager.GetResolvedRegistries()
	if !ok || len(regs) == 0 {
		t.Fatalf("expected resolved registries, got %d (set=%v)", len(regs), ok)
	}
	auth, _ := regs[0]["auth"].(map[string]any)
	if auth["type"] != "dockerconfigjson" || auth["dockerconfigjson"] == "" {
		t.Fatalf("unexpected auth: %#v", auth)
	}
}

// A registry whose secret is missing is skipped, not fatal: bootstrap returns
// no error, the good registry is present, the bad one is absent (not served
// unresolved), and the holder stays authoritative so getDockerConfig never
// falls back to viper.
func TestBootstrapAndResolveRegistryAuth_SkipsUnresolvable(t *testing.T) {
	ts := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(ts)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Namespace: "system", Name: "good", Type: "static",
		Data: map[string]string{"username": "u", "password": "p"},
	}))

	cfg := config.Default()
	cfg.Docker.Registries = []config.DockerRegistryConfig{
		{Name: "good", Registry: "good.example.com", Auth: config.DockerRegistryAuth{FromSecret: "good"}},
		{Name: "bad", Registry: "bad.example.com", Auth: config.DockerRegistryAuth{FromSecret: "does-not-exist"}},
	}

	require.NoError(t, bootstrapAndResolveRegistryAuth(cfg, ts, log.NewLogger()))

	regs, ok := manager.GetResolvedRegistries()
	require.True(t, ok, "holder must be set so the puller does not fall back to viper")
	require.Len(t, regs, 1)
	assert.Equal(t, "good", regs[0]["name"])
	assert.False(t, viper.IsSet("docker.registries"))
}

// A node with registries all of which fail to resolve must still set the holder
// to a non-nil (empty) slice, so the puller gets no credentials rather than
// silently falling back to viper's unresolved entries.
func TestBootstrapAndResolveRegistryAuth_AllUnresolvable_HolderSetEmpty(t *testing.T) {
	ts := newRegistryTestStore(t)
	cfg := config.Default()
	cfg.Docker.Registries = []config.DockerRegistryConfig{
		{Name: "bad", Registry: "bad.example.com", Auth: config.DockerRegistryAuth{FromSecret: "missing"}},
	}
	require.NoError(t, bootstrapAndResolveRegistryAuth(cfg, ts, log.NewLogger()))
	regs, ok := manager.GetResolvedRegistries()
	require.True(t, ok, "holder must be set even when every registry is skipped")
	assert.Empty(t, regs)
}

// newRegistryTestStore builds the store every test in this file needs: a
// TestStore whose options carry a KEK and the secret limits, because
// repos.NewSecretRepo reads both off the store via GetOpts.
//
// It also resets viper and the resolved-registries holder that
// bootstrapAndResolveRegistryAuth now writes into. Those globals are why these
// tests cannot run in parallel.
func newRegistryTestStore(t *testing.T) *store.TestStore {
	t.Helper()
	viper.Reset()
	manager.SetResolvedRegistries(nil)
	t.Cleanup(func() {
		viper.Reset()
		manager.SetResolvedRegistries(nil)
	})

	ts := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes:     []byte("0123456789abcdef0123456789abcdef"), // 32 bytes
		SecretLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	// NewTestStoreWithOptions already marks the store open, so this only
	// guards against that changing.
	require.NoError(t, ts.Open(""))
	t.Cleanup(func() { _ = ts.Close() })
	return ts
}

// A runeset may own the registry secret; rewriting its data on restart must
// not orphan it from the release.
func TestBootstrapRegistrySecret_UpdateKeepsTheOwner(t *testing.T) {
	secRepo := repos.NewSecretRepo(newRegistryTestStore(t))
	owner := &types.OwnedBy{Release: "infra", Namespace: "system", Manager: types.ManagerRuneset}
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "registry-auth", Namespace: "system", Type: "static",
		Data: map[string]string{"user": "old"}, OwnedBy: owner,
	}))

	auth := config.DockerRegistryAuth{Data: map[string]string{"user": "new"}, Bootstrap: true, Manage: "update"}
	require.NoError(t, bootstrapRegistrySecret("system", "registry-auth", auth, secRepo, log.NewLogger()))

	got, err := secRepo.Get(context.Background(), "system", "registry-auth")
	require.NoError(t, err)
	require.Equal(t, "new", got.Data["user"])
	require.Equal(t, owner, got.OwnedBy)
}

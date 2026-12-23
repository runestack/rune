package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/spf13/viper"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRegistryAdmin_AddListGetUpdateRemove(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := store.NewTestStoreWithOptions(store.StoreOptions{})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	// start from empty
	viper.Set("docker.registries", []map[string]any{})

	// add
	_, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name:     "ghcr-main",
		Registry: "ghcr.io",
		Auth:     &generated.RegistryAuthConfig{Username: "${GHCR_USER}", Password: "${GHCR_PAT}", Bootstrap: true, Manage: "update"},
	}})
	if err != nil {
		t.Fatalf("add error: %v", err)
	}

	// list
	lr, err := svc.ListRegistries(ctx, &generated.ListRegistriesRequest{})
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	if len(lr.GetRegistries()) != 1 {
		t.Fatalf("expected 1 registry, got %d", len(lr.GetRegistries()))
	}

	// get
	gr, err := svc.GetRegistry(ctx, &generated.GetRegistryRequest{Name: "ghcr-main"})
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if gr.Registry.GetRegistry() != "ghcr.io" {
		t.Fatalf("unexpected registry host: %s", gr.Registry.GetRegistry())
	}

	// update
	_, err = svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name:     "ghcr-main",
		Registry: "ghcr.io",
		Auth:     &generated.RegistryAuthConfig{Token: "abc", Manage: "ignore"},
	}})
	if err != nil {
		t.Fatalf("update error: %v", err)
	}

	// remove
	_, err = svc.RemoveRegistry(ctx, &generated.RemoveRegistryRequest{Name: "ghcr-main"})
	if err != nil {
		t.Fatalf("remove error: %v", err)
	}
	lr2, _ := svc.ListRegistries(ctx, &generated.ListRegistriesRequest{})
	if len(lr2.GetRegistries()) != 0 {
		t.Fatalf("expected 0 after remove, got %d", len(lr2.GetRegistries()))
	}
}

// List and Get must never echo a credential back: an operator who put an
// inline password or token in the runefile sees a mask, with no reveal option.
func TestRegistryAdmin_ListAndGetRedactSecrets(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.Set("docker.registries", []map[string]any{{
		"name":     "inline",
		"registry": "reg.example.com",
		"auth": map[string]any{
			"type":     "basic",
			"username": "alice",
			"password": "s3cr3t-pass",
			"token":    "s3cr3t-token",
			"data":     map[string]any{"password": "inline-data-secret"},
		},
	}})
	svc := NewAdminService(store.NewTestStoreWithOptions(store.StoreOptions{}), log.GetDefaultLogger())
	ctx := context.Background()

	check := func(a *generated.RegistryAuthConfig) {
		if a.GetUsername() != "alice" {
			t.Fatalf("username should stay visible, got %q", a.GetUsername())
		}
		if a.GetPassword() == "s3cr3t-pass" || a.GetPassword() == "" {
			t.Fatalf("password not redacted: %q", a.GetPassword())
		}
		if a.GetToken() == "s3cr3t-token" || a.GetToken() == "" {
			t.Fatalf("token not redacted: %q", a.GetToken())
		}
		if a.GetData()["password"] == "inline-data-secret" {
			t.Fatalf("inline data secret not redacted: %q", a.GetData()["password"])
		}
	}

	lr, err := svc.ListRegistries(ctx, &generated.ListRegistriesRequest{})
	if err != nil || len(lr.GetRegistries()) != 1 {
		t.Fatalf("list: err=%v n=%d", err, len(lr.GetRegistries()))
	}
	check(lr.GetRegistries()[0].GetAuth())

	gr, err := svc.GetRegistry(ctx, &generated.GetRegistryRequest{Name: "inline"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	check(gr.GetRegistry().GetAuth())
}

// A partial update must not drop a stored credential, and the redaction mask a
// list/get returns must never be written back as the real secret.
func TestRegistryAdmin_UpdatePreservesSecretAndRejectsMask(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.Set("docker.registries", []map[string]any{{
		"name":     "reg",
		"registry": "reg.example.com",
		"auth":     map[string]any{"type": "basic", "username": "alice", "password": "real-pass"},
	}})
	svc := NewAdminService(store.NewTestStoreWithOptions(store.StoreOptions{}), log.GetDefaultLogger())
	ctx := context.Background()

	// Rotate only the username, sending no password: the stored one must survive.
	_, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "reg", Registry: "reg.example.com",
		Auth: &generated.RegistryAuthConfig{Username: "alice2"},
	}})
	if err != nil {
		t.Fatalf("update username: %v", err)
	}
	// Simulate a list -> update round-trip: the caller echoes back the masked
	// password. It must be treated as unchanged, not stored as the literal mask.
	_, err = svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "reg", Registry: "reg.example.com",
		Auth: &generated.RegistryAuthConfig{Username: "alice2", Password: redactedMask},
	}})
	if err != nil {
		t.Fatalf("update round-trip: %v", err)
	}

	var regs []map[string]any
	if err := viper.UnmarshalKey("docker.registries", &regs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	auth := regs[0]["auth"].(map[string]any)
	if auth["password"] != "real-pass" {
		t.Fatalf("password should be preserved and unmasked, got %q", auth["password"])
	}
	if auth["username"] != "alice2" {
		t.Fatalf("username rotation not applied, got %q", auth["username"])
	}
}

// Add and Update refuse a fromSecret with no usable credential now (ECR/GCP
// excepted — they can pull through the node's role), so a typo'd or empty
// reference is caught at write time rather than failing pulls later. This only
// guards the admin path; a fromSecret written straight into the runefile is not
// checked.
func TestRegistryAdmin_RefusesUnresolvableFromSecret(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	viper.Set("docker.registries", []map[string]any{})
	svc := NewAdminService(store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes:     []byte("0123456789abcdef0123456789abcdef"),
		SecretLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	}), log.GetDefaultLogger())
	ctx := context.Background()

	_, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "reg", Registry: "reg.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "nope"},
	}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("add: want FailedPrecondition, got %v", err)
	}

	_, err = svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "reg", Registry: "reg.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "nope"},
	}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("update: want FailedPrecondition, got %v", err)
	}
}

func TestRegistryAdmin_BootstrapAuth_Normalize(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := store.NewTestStoreWithOptions(store.StoreOptions{})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{{
		"name":     "dockerhub",
		"registry": "index.docker.io",
		"auth": map[string]any{
			"username": "${DOCKER_USER}",
			"password": "${DOCKER_PASS}",
		},
	}})
	_, err := svc.BootstrapAuth(ctx, &generated.BootstrapAuthRequest{All: true})
	if err != nil {
		t.Fatalf("bootstrap error: %v", err)
	}
	lr, _ := svc.ListRegistries(ctx, &generated.ListRegistriesRequest{})
	if len(lr.GetRegistries()) != 1 {
		t.Fatalf("expected 1 registry")
	}
	// type should be inferred
	if lr.GetRegistries()[0].GetAuth().GetType() == "" {
		t.Fatalf("expected inferred type")
	}
}

func TestAdminBootstrap_LocalOnlyDefault(t *testing.T) {
	st := store.NewTestStore()
	t.Cleanup(func() { st.Close() })
	svc := NewAdminService(st, nil)

	// Should succeed when no users exist (peer check best-effort; not enforced in test)
	resp, err := svc.AdminBootstrap(context.Background(), nil)
	if err != nil {
		t.Fatalf("bootstrap failed: %v", err)
	}
	if resp.TokenSecret == "" {
		t.Fatalf("expected token secret")
	}
}

// TestAdminBootstrap_SecondCallRejected is the security regression for the
// public/unauthenticated AdminBootstrap endpoint: once a cluster is
// bootstrapped (root holds an admin token), a second call must be REFUSED.
// Otherwise anyone who can reach the API could re-bootstrap and mint a fresh
// cluster-admin token on an already-configured cluster — a privilege
// escalation, since the endpoint requires no auth.
func TestAdminBootstrap_SecondCallRejected(t *testing.T) {
	st := store.NewTestStore()
	t.Cleanup(func() { st.Close() })
	svc := NewAdminService(st, nil)
	ctx := context.Background()

	// First run succeeds.
	if _, err := svc.AdminBootstrap(ctx, nil); err != nil {
		t.Fatalf("first bootstrap failed: %v", err)
	}

	// Second call must be rejected with FailedPrecondition.
	_, err := svc.AdminBootstrap(ctx, nil)
	if err == nil {
		t.Fatal("second bootstrap succeeded — anyone could re-mint a cluster-admin token")
	}
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition on re-bootstrap, got %v (%v)", status.Code(err), err)
	}
}

func TestPolicyCRUD_MVP(t *testing.T) {
	st := store.NewTestStore()
	t.Cleanup(func() { st.Close() })
	svc := NewAdminService(st, nil)

	// Create
	_, err := svc.PolicyCreate(context.Background(), &generated.PolicyCreateRequest{Policy: &generated.Policy{Name: "dev"}})
	if err != nil {
		t.Fatalf("create policy: %v", err)
	}
	// Get
	if _, err := svc.PolicyGet(context.Background(), &generated.PolicyGetRequest{Name: "dev"}); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	// List
	if _, err := svc.PolicyList(context.Background(), &generated.PolicyListRequest{}); err != nil {
		t.Fatalf("list policy: %v", err)
	}
	// Delete
	if _, err := svc.PolicyDelete(context.Background(), &generated.PolicyDeleteRequest{Name: "dev"}); err != nil {
		t.Fatalf("delete policy: %v", err)
	}
}

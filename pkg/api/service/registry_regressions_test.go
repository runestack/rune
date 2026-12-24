package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/spf13/viper"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ListRegistries surfaces a map-form fromSecret (name + namespace) as its
// canonical ns/name reference, not as empty or a raw map — the display path must
// understand the map form the runefile and the startup resolver also accept.
func TestListRegistries_MapFormFromSecret(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{
			"type": "ecr", "bootstrap": true,
			"fromSecret": map[string]any{"name": "sec", "namespace": "other"},
			"data":       map[string]any{"awsSecretAccessKey": "AKIAliteral"},
		}},
	})
	resp, err := svc.ListRegistries(context.Background(), &generated.ListRegistriesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetRegistries()) != 1 {
		t.Fatalf("want 1 registry, got %d", len(resp.GetRegistries()))
	}
	got := resp.GetRegistries()[0].GetAuth()
	if got.GetFromSecret() != "other/sec" {
		t.Fatalf("map-form fromSecret: want other/sec, got %q", got.GetFromSecret())
	}
	if !got.GetBootstrap() {
		t.Fatal("bootstrap flag lost in list")
	}
	if v := got.GetData()["awsSecretAccessKey"]; v != redactedMask {
		t.Fatalf("seed value not redacted in list: %q", v)
	}
}

// A stored entry carrying only a region and no explicit type is understood as
// ECR (the region implies the cloud kind), so it lists as ecr and keeps its
// region rather than reading as an unconfigured entry.
func TestListRegistries_StoredRegionWithoutType(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"region": "us-east-1"}},
	})
	resp, err := svc.ListRegistries(context.Background(), &generated.ListRegistriesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetRegistries()[0].GetAuth()
	if got.GetType() != "ecr" || got.GetRegion() != "us-east-1" {
		t.Fatalf("stored region without type: want type=ecr region=us-east-1, got type=%q region=%q", got.GetType(), got.GetRegion())
	}
}

// resolveBootstrapSeed is the single invariant that stops an update from
// overwriting a shared secret. Tested here directly rather than per command: a
// re-point to a different secret carries nothing from the old seed, counts only
// unmasked data as new credentials, and refuses a bootstrap re-point that brings
// no credentials (which would recreate the newly named secret from the old login
// at the next start).
func TestResolveBootstrapSeed(t *testing.T) {
	old := map[string]any{"username": "alice", "password": "oldsec"}
	const mask = redactedMask
	cases := []struct {
		name                              string
		oldData                           map[string]any
		reqData                           map[string]string
		refChanged, reqBootstrap, wasBoot bool
		wantBoot                          bool
		wantSeed                          map[string]any
		wantErr                           bool
	}{
		{name: "repoint bootstrap without data is refused",
			oldData: old, refChanged: true, reqBootstrap: true, wasBoot: true, wantErr: true},
		{name: "repoint with new data seeds only the new creds",
			oldData: old, reqData: map[string]string{"username": "bob", "password": "NEW"},
			refChanged: true, reqBootstrap: true, wasBoot: true,
			wantBoot: true, wantSeed: map[string]any{"username": "bob", "password": "NEW"}},
		{name: "repoint with only a new password is refused as half a credential",
			oldData: old, reqData: map[string]string{"password": "NEW"},
			refChanged: true, wasBoot: true, wantErr: true},
		{name: "repoint with only a new username is refused as half a credential",
			oldData: old, reqData: map[string]string{"username": "bob"},
			refChanged: true, wasBoot: true, wantErr: true},
		{name: "repoint with a token alone is a usable seed",
			oldData: old, reqData: map[string]string{"token": "NEWTOK"},
			refChanged: true, reqBootstrap: true, wasBoot: true,
			wantBoot: true, wantSeed: map[string]any{"token": "NEWTOK"}},
		{name: "repoint echoing masked data (API read-modify-write) is refused",
			oldData: old, reqData: map[string]string{"username": mask, "password": mask},
			refChanged: true, reqBootstrap: true, wasBoot: true, wantErr: true},
		{name: "in-place edit merges new over old",
			oldData: old, reqData: map[string]string{"password": "NEW"}, wasBoot: true,
			wantBoot: true, wantSeed: map[string]any{"username": "alice", "password": "NEW"}},
		{name: "in-place masked echo keeps the seed unchanged",
			oldData: old, reqData: map[string]string{"username": mask, "password": mask}, wasBoot: true,
			wantBoot: true, wantSeed: old},
		{name: "repoint with no seed and no bootstrap becomes a plain reference",
			oldData: old, refChanged: true, wasBoot: true, wantBoot: false, wantSeed: nil},
		{name: "data without bootstrap on a plain entry is refused",
			reqData: map[string]string{"password": "NEW"}, wantErr: true},
		{name: "hand-written fromSecret with all-masked data is accepted and seeds nothing",
			oldData: old, reqData: map[string]string{"username": mask, "password": mask},
			wantBoot: false, wantSeed: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			boot, seed, err := resolveBootstrapSeed(tc.oldData, tc.reqData, tc.refChanged, tc.reqBootstrap, tc.wasBoot)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got boot=%v seed=%v", boot, seed)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if boot != tc.wantBoot {
				t.Fatalf("bootstrap: want %v, got %v", tc.wantBoot, boot)
			}
			if !seedEqual(seed, tc.wantSeed) {
				t.Fatalf("seed: want %v, got %v", tc.wantSeed, seed)
			}
		})
	}
}

func seedEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A bootstrap entry keeps its inline `data` when an update also touches
// fromSecret: that data is the seed startup reads to create the secret, so
// dropping it would leave pulls failing after a restart. dropInlineCreds used
// to remove it.
func TestUpdateRegistry_BootstrapKeepsSeedDataOnFromSecretUpdate(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	viper.Set("docker.registries", []map[string]any{
		{"name": "boot", "registry": "boot.example.com", "auth": map[string]any{
			"fromSecret": "made", "bootstrap": true, "data": map[string]any{"password": "seed-pw"}}},
	})

	// Update re-sends --from-secret and new --data on the bootstrap entry.
	_, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "boot", Registry: "boot.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "made", Bootstrap: true, Data: map[string]string{"password": "seed-pw2"}},
	}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "boot")
	dm, ok := auth["data"].(map[string]any)
	if !ok || asString(dm["password"]) != "seed-pw2" {
		t.Fatalf("bootstrap seed data lost on fromSecret update: auth=%v", auth)
	}

	// Sending --from-secret again (no data) must not wipe the stored seed.
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "boot", Registry: "boot.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "made"},
	}}); err != nil {
		t.Fatalf("update 2: %v", err)
	}
	auth = authOfName(t, "boot")
	if dm, ok := auth["data"].(map[string]any); !ok || asString(dm["password"]) != "seed-pw2" {
		t.Fatalf("re-sending fromSecret wiped the bootstrap seed: auth=%v", auth)
	}
}

// A non-bootstrap entry still drops inline credentials when it gains a
// fromSecret, so none sits unused in the plaintext runefile.
func TestUpdateRegistry_NonBootstrapDropsInlineOnFromSecret(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "s", map[string]string{"token": "tok"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "basic", "username": "u", "password": "pw"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Registry: "r.example.com", Auth: &generated.RegistryAuthConfig{FromSecret: "s"},
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "r")
	if _, ok := auth["password"]; ok {
		t.Fatalf("inline password left beside fromSecret: %v", auth)
	}
}

// TestRegistry takes registryMu only for the read-and-resolve section and
// releases it before the provider call (which can be a slow cloud round-trip):
// while another RPC holds the lock, TestRegistry blocks at the read; once the
// lock frees it runs to completion. Holding the lock across the provider call
// would stall every other registry RPC for the duration.
func TestTestRegistry_LockScopedToReadNotProviderCall(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "token", "token": "tok"}},
	})

	svc.registryMu.Lock() // stand in for another registry RPC in flight
	done := make(chan error, 1)
	go func() {
		_, err := svc.TestRegistry(ctx, &generated.TestRegistryRequest{Name: "r"})
		done <- err
	}()
	select {
	case <-done:
		svc.registryMu.Unlock()
		t.Fatal("TestRegistry read the entry while another RPC held registryMu")
	case <-time.After(100 * time.Millisecond):
		// Still blocked on the read, as it should be.
	}
	svc.registryMu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("TestRegistry after lock release: %v", err)
	}
}

// Parallel registry RPCs must neither crash on viper's maps nor lose each
// other's entries. Without the per-service mutex and the copy in
// normalizeAuthMap this races (go test -race) and drops adds.
func TestRegistryRPCs_ConcurrentAddsAndReadsAreSafe(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{})

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
				Name: fmt.Sprintf("reg-%d", i), Registry: fmt.Sprintf("r%d.example.com", i),
				Auth: &generated.RegistryAuthConfig{Type: "basic", Username: "u", Password: "pw"},
			}})
			_, _ = svc.ListRegistries(ctx, &generated.ListRegistriesRequest{})
			_, _ = svc.RegistriesStatus(ctx, &generated.RegistriesStatusRequest{})
		}(i)
	}
	wg.Wait()

	resp, err := svc.ListRegistries(ctx, &generated.ListRegistriesRequest{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(resp.GetRegistries()) != n {
		t.Fatalf("parallel adds lost entries: have %d of %d", len(resp.GetRegistries()), n)
	}
}

// TestRegistry must report the resolve failure, not a hollow "ok": an entry
// whose secret is missing or carries no usable credential would otherwise look
// healthy while real pulls fail.
func TestTestRegistry_SurfacesResolveFailure(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "basic", "fromSecret": "missing"}},
	})
	resp, err := svc.TestRegistry(ctx, &generated.TestRegistryRequest{Name: "r"})
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if resp.GetOk() {
		t.Fatalf("test reported ok for an unresolvable fromSecret: %q", resp.GetMessage())
	}
}

// ECR/GCP authenticate through the node's role, so add/update accept a
// fromSecret whose secret carries no explicit credential — matching what
// startup keeps. A basic entry with the same empty secret is still refused.
func TestCheckResolvable_EcrGcpKeylessAccepted(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "ecr-sec", map[string]string{"region": "us-east-1"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{})

	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "ecr", Registry: "123.dkr.ecr.us-east-1.amazonaws.com",
		Auth: &generated.RegistryAuthConfig{Type: "ecr", Region: "us-east-1", FromSecret: "ecr-sec"},
	}}); err != nil {
		t.Fatalf("ecr keyless add refused: %v", err)
	}
	_, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "basic", Registry: "b.example.com",
		Auth: &generated.RegistryAuthConfig{Type: "basic", FromSecret: "ecr-sec"},
	}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("basic entry with no usable credential: want FailedPrecondition, got %v", err)
	}
}

// --password on its own cannot authenticate against a fromSecret or token
// entry (there is no username to pair it with) and would drop the working
// credential. Refuse it; a basic entry that already has a username is fine.
func TestUpdateRegistry_RefusesPasswordOnlyOnSecretOrToken(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "s", map[string]string{"token": "tok"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "sec", "registry": "s.example.com", "auth": map[string]any{"fromSecret": "s"}},
		{"name": "tok", "registry": "t.example.com", "auth": map[string]any{"type": "token", "token": "abc"}},
		{"name": "basic", "registry": "b.example.com", "auth": map[string]any{"type": "basic", "username": "u", "password": "old"}},
	})

	for _, name := range []string{"sec", "tok"} {
		_, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
			Name: name, Auth: &generated.RegistryAuthConfig{Password: "lonely"},
		}})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: password-only update should be refused, got %v", name, err)
		}
	}
	// A basic entry with an existing username: a plain password rotation is fine.
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "basic", Auth: &generated.RegistryAuthConfig{Password: "new"},
	}}); err != nil {
		t.Fatalf("password rotation on a basic entry should be allowed: %v", err)
	}
	if asString(authOfName(t, "basic")["password"]) != "new" {
		t.Fatal("password rotation did not take effect")
	}
}

// Re-pointing a bootstrap entry at a new secret carries nothing from the old
// seed, so the seed supplied must be usable on its own. A lone password would,
// at the next start, write half a credential into the newly named secret and
// replace whatever worked there — refuse it through UpdateRegistry itself, not
// only in the seed helper, and a username+password seed still goes through.
func TestUpdateRegistry_RefusesLonePasswordSeedOnRepoint(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "boot", "registry": "b.example.com", "auth": map[string]any{
			"fromSecret": "old-ref", "bootstrap": true,
			"data": map[string]any{"username": "alice", "password": "old"}}},
	})

	// Re-point to a different secret with only a password: refused.
	_, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "boot", Auth: &generated.RegistryAuthConfig{FromSecret: "new-ref", Bootstrap: true, Data: map[string]string{"password": "lonely"}},
	}})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("lone-password seed on a re-point should be refused, got %v", err)
	}
	// The stored entry must be untouched by the refused update.
	if got := authOfName(t, "boot"); fromSecretRef(got["fromSecret"]) != "old-ref" {
		t.Fatalf("refused update changed the stored reference: %v", got)
	}

	// Re-point to the same new secret with a full pair: accepted, seeded with it.
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "boot", Auth: &generated.RegistryAuthConfig{FromSecret: "new-ref", Bootstrap: true, Data: map[string]string{"username": "bob", "password": "pw"}},
	}}); err != nil {
		t.Fatalf("a username+password seed on a re-point should be allowed: %v", err)
	}
	auth := authOfName(t, "boot")
	dm, ok := auth["data"].(map[string]any)
	if !ok || asString(dm["username"]) != "bob" || asString(dm["password"]) != "pw" {
		t.Fatalf("re-point did not seed the new credentials: %v", auth)
	}
}

// Add drops an inline credential supplied beside a fromSecret (non-bootstrap),
// and never stores the redaction mask as a password.
func TestAddRegistry_DropsInlineBesideFromSecretAndFiltersMask(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "s", map[string]string{"token": "tok"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{})

	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Registry: "r.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "s", Password: "inline-pw"},
	}}); err != nil {
		t.Fatalf("add: %v", err)
	}
	auth := authOfName(t, "r")
	if _, ok := auth["password"]; ok {
		t.Fatalf("inline password stored beside fromSecret: %v", auth)
	}

	// Adding with the literal mask must not store it as a real password.
	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "m", Registry: "m.example.com",
		Auth: &generated.RegistryAuthConfig{Type: "basic", Username: "u", Password: redactedMask},
	}}); err != nil {
		t.Fatalf("add mask: %v", err)
	}
	if got := asString(authOfName(t, "m")["password"]); got == redactedMask {
		t.Fatal("stored the redaction mask as a password")
	}
}

// Switching an entry to a cloud-identity type clears the stale basic/token
// credential, so an old password does not linger in the runefile.
func TestUpdateRegistry_SwitchToEcrClearsPassword(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "basic", "username": "u", "password": "old"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Auth: &generated.RegistryAuthConfig{Type: "ecr", Region: "us-east-1"},
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "r")
	if _, ok := auth["password"]; ok {
		t.Fatalf("old password left after switch to ecr: %v", auth)
	}
	if _, ok := auth["username"]; ok {
		t.Fatalf("old username left after switch to ecr: %v", auth)
	}
}

// A token entry switched to basic drops the stale token (applyInlineType).
func TestUpdateRegistry_TokenToBasicClearsToken(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "token", "token": "abc"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Auth: &generated.RegistryAuthConfig{Username: "u", Password: "p"},
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "r")
	if _, ok := auth["token"]; ok {
		t.Fatalf("stale token left after switch to basic: %v", auth)
	}
	if asString(auth["type"]) != "basic" {
		t.Fatalf("type not switched to basic: %v", auth)
	}
}

// A real runefile on disk, read back after the RPCs: a bootstrap entry's seed
// persists (so the secret can be recreated on restart) and the resolved secret
// value never lands in the file.
func TestRunefileOnDisk_BootstrapSeedPersistsNoResolvedLeak(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	dir := t.TempDir()
	path := filepath.Join(dir, "runefile.yaml")
	if err := os.WriteFile(path, []byte("docker:\n  registries: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	viper.SetConfigFile(path)
	if err := viper.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	st := kekStore(t)
	// A secret whose value must never reach the file.
	seedSecret(t, st, "system", "ghcr", map[string]string{"username": "u", "password": "store-only-pw"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()

	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "boot", Registry: "boot.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "made", Bootstrap: true, Data: map[string]string{"password": "seed-pw"}},
	}}); err != nil {
		t.Fatalf("add bootstrap: %v", err)
	}
	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "ghcr", Registry: "ghcr.io",
		Auth: &generated.RegistryAuthConfig{Type: "basic", FromSecret: "ghcr"},
	}}); err != nil {
		t.Fatalf("add fromSecret: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	onDisk := string(raw)
	if !strings.Contains(onDisk, "seed-pw") {
		t.Fatalf("bootstrap seed not persisted to the runefile:\n%s", onDisk)
	}
	if strings.Contains(onDisk, "store-only-pw") {
		t.Fatalf("resolved secret value leaked into the runefile:\n%s", onDisk)
	}
}

// --- registry auth: canonicalize by kind, keyless ECR, map-form reads ---

// Switching an inline entry to a bootstrap fromSecret entry (with a new data
// seed) drops the old inline basic credential — it would otherwise linger in the
// plaintext runefile even though the puller ignores it.
func TestUpdateRegistry_BootstrapFromSecretDropsOldInline(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "basic", "username": "old", "password": "oldpw"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Auth: &generated.RegistryAuthConfig{FromSecret: "made", Bootstrap: true, Data: map[string]string{"username": "seeduser", "password": "seed"}},
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "r")
	// The old inline username/password must not linger beside the new fromSecret;
	// the bootstrap seed lives under data, not at the top level.
	if asString(auth["username"]) != "" || asString(auth["password"]) != "" {
		t.Fatalf("old inline credential left at the top level of a bootstrap fromSecret entry: %v", auth)
	}
	if asString(auth["fromSecret"]) != "made" || !boolOf(auth["bootstrap"]) {
		t.Fatalf("fromSecret/bootstrap not set: %v", auth)
	}
	if dm, _ := auth["data"].(map[string]any); asString(dm["username"]) != "seeduser" || asString(dm["password"]) != "seed" {
		t.Fatalf("bootstrap seed not kept: %v", auth)
	}
}

// Sending a complete inline credential (username+password) to a bootstrap
// fromSecret entry switches it to a basic entry and drops the stale seed data.
func TestUpdateRegistry_InlineCredsOnBootstrapDropStaleData(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"fromSecret": "made", "bootstrap": true, "data": map[string]any{"password": "seed"}}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Auth: &generated.RegistryAuthConfig{Username: "u", Password: "p"},
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "r")
	for _, k := range []string{"fromSecret", "data", "bootstrap"} {
		if _, ok := auth[k]; ok {
			t.Fatalf("stale %s left after switch to basic: %v", k, auth)
		}
	}
	if asString(auth["username"]) != "u" || asString(auth["password"]) != "p" {
		t.Fatalf("basic credential not applied: %v", auth)
	}
}

// --type none clears every credential; --type token clears the old basic one.
func TestUpdateRegistry_TypeNoneAndTypeTokenClearOldCreds(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "n", "registry": "n.example.com", "auth": map[string]any{"type": "basic", "username": "u", "password": "p"}},
		{"name": "t", "registry": "t.example.com", "auth": map[string]any{"type": "basic", "username": "u", "password": "p"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "n", Auth: &generated.RegistryAuthConfig{Type: "none"},
	}}); err != nil {
		t.Fatalf("update none: %v", err)
	}
	for _, k := range []string{"username", "password", "token", "fromSecret"} {
		if _, ok := authOfName(t, "n")[k]; ok {
			t.Fatalf("--type none left %s: %v", k, authOfName(t, "n"))
		}
	}
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "t", Auth: &generated.RegistryAuthConfig{Type: "token", Token: "tok"},
	}}); err != nil {
		t.Fatalf("update token: %v", err)
	}
	auth := authOfName(t, "t")
	if asString(auth["token"]) != "tok" {
		t.Fatalf("token not applied: %v", auth)
	}
	for _, k := range []string{"username", "password"} {
		if _, ok := auth[k]; ok {
			t.Fatalf("--type token left basic %s: %v", k, auth)
		}
	}
}

// Switching to gcp clears a stale basic credential (as ecr already does).
func TestUpdateRegistry_SwitchToGcpClearsCredentials(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"type": "basic", "username": "u", "password": "p"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "r", Auth: &generated.RegistryAuthConfig{Type: "gcp"},
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}
	auth := authOfName(t, "r")
	for _, k := range []string{"username", "password", "token"} {
		if _, ok := auth[k]; ok {
			t.Fatalf("stale %s left after switch to gcp: %v", k, auth)
		}
	}
}

// Keyless ECR via a fromSecret is accepted with no --type (region implies ecr)
// on add, and re-pointing a stored ECR entry with --from-secret keeps the type.
func TestRegistry_KeylessEcrFromSecretAcceptedWithoutType(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "ecrsec", map[string]string{"foo": "bar"}) // no usable cred
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{})

	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "ecr", Registry: "123.dkr.ecr.us-east-1.amazonaws.com",
		Auth: &generated.RegistryAuthConfig{Region: "us-east-1", FromSecret: "ecrsec"}, // no Type
	}}); err != nil {
		t.Fatalf("keyless ecr add without --type refused: %v", err)
	}
	if asString(authOfName(t, "ecr")["type"]) != "ecr" {
		t.Fatalf("add did not infer ecr: %v", authOfName(t, "ecr"))
	}

	viper.Set("docker.registries", []map[string]any{
		{"name": "ecr2", "registry": "r2", "auth": map[string]any{"type": "ecr", "region": "us-east-1"}},
	})
	if _, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "ecr2", Auth: &generated.RegistryAuthConfig{FromSecret: "ecrsec"}, // no Type; stored is ecr
	}}); err != nil {
		t.Fatalf("re-point stored ecr with --from-secret refused: %v", err)
	}
	if asString(authOfName(t, "ecr2")["fromSecret"]) != "ecrsec" {
		t.Fatalf("fromSecret not stored: %v", authOfName(t, "ecr2"))
	}
}

// status and test understand the map form of fromSecret.
func TestReadCalls_UnderstandMapFormFromSecret(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "s", map[string]string{"token": "tok"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "r", "registry": "r.example.com", "auth": map[string]any{"fromSecret": map[string]any{"name": "s", "namespace": "system"}}},
	})

	st2, err := svc.RegistriesStatus(ctx, &generated.RegistriesStatusRequest{})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(st2.GetRegistries()) != 1 || !st2.GetRegistries()[0].GetAuthConfigured() {
		t.Fatalf("map-form fromSecret reported unconfigured: %+v", st2.GetRegistries())
	}
	tr, err := svc.TestRegistry(ctx, &generated.TestRegistryRequest{Name: "r"})
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if strings.Contains(tr.GetMessage(), "no provider") {
		t.Fatalf("map-form fromSecret not resolved by test: %q", tr.GetMessage())
	}
}

// A lone --username (no password) on a fromSecret/token entry is refused, like
// a lone --password, instead of dropping the working credential.
func TestUpdateRegistry_RefusesUsernameOnly(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "s", map[string]string{"token": "tok"})
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "sec", "registry": "s.example.com", "auth": map[string]any{"fromSecret": "s"}},
		{"name": "tok", "registry": "t.example.com", "auth": map[string]any{"type": "token", "token": "abc"}},
	})
	for _, name := range []string{"sec", "tok"} {
		_, err := svc.UpdateRegistry(ctx, &generated.UpdateRegistryRequest{Registry: &generated.RegistryConfig{
			Name: name, Auth: &generated.RegistryAuthConfig{Username: "lonely"},
		}})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: username-only update should be refused, got %v", name, err)
		}
	}
}

// add never stores the redaction mask as a real token or inline data value.
func TestAddRegistry_MaskNotStoredForTokenOrData(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	svc := NewAdminService(kekStore(t), log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{})

	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "tok", Registry: "t.example.com",
		Auth: &generated.RegistryAuthConfig{Type: "token", Token: redactedMask},
	}}); err != nil {
		t.Fatalf("add token: %v", err)
	}
	if asString(authOfName(t, "tok")["token"]) == redactedMask {
		t.Fatal("stored the mask as a token")
	}

	if _, err := svc.AddRegistry(ctx, &generated.AddRegistryRequest{Registry: &generated.RegistryConfig{
		Name: "boot", Registry: "b.example.com",
		Auth: &generated.RegistryAuthConfig{FromSecret: "made", Bootstrap: true, Data: map[string]string{"password": redactedMask}},
	}}); err != nil {
		t.Fatalf("add data: %v", err)
	}
	if dm, _ := authOfName(t, "boot")["data"].(map[string]any); asString(dm["password"]) == redactedMask {
		t.Fatal("stored the mask as inline data")
	}
}

// test on a keyless ECR fromSecret entry gets past the credential check (ECR is
// exempt), rather than being rejected as carrying no usable credential.
func TestTestRegistry_KeylessEcrExemptFromCredentialCheck(t *testing.T) {
	viper.Reset()
	defer viper.Reset()
	st := kekStore(t)
	seedSecret(t, st, "system", "ecrsec", map[string]string{"foo": "bar"}) // no usable cred
	svc := NewAdminService(st, log.GetDefaultLogger())
	ctx := context.Background()
	viper.Set("docker.registries", []map[string]any{
		{"name": "ecr", "registry": "123.dkr.ecr.us-east-1.amazonaws.com", "auth": map[string]any{"type": "ecr", "region": "us-east-1", "fromSecret": "ecrsec"}},
	})
	tr, err := svc.TestRegistry(ctx, &generated.TestRegistryRequest{Name: "ecr"})
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if strings.Contains(tr.GetMessage(), "no usable") || strings.Contains(tr.GetMessage(), "no provider") {
		t.Fatalf("keyless ECR wrongly blocked at the credential check: %q", tr.GetMessage())
	}
}

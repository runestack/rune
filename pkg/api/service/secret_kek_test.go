package service

import (
	"context"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func kb(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

func secretLimits() store.Limits {
	return store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}
}

// seedUnder writes a secret directly through a repo keyed with `key`, bypassing
// any store gate, so tests can plant records a service's key cannot read.
func seedUnder(t *testing.T, st store.Store, key []byte, ns, name string, owner *types.OwnedBy) {
	t.Helper()
	open := &store.SecretKeyGate{}
	open.Set(true, "")
	r := repos.NewSecretRepo(st, repos.WithKEKBytes(key), repos.WithKEKGate(open), repos.WithSecretLimits(secretLimits()))
	if err := r.Create(context.Background(), &types.Secret{Name: name, Namespace: ns, Data: map[string]string{"k": "v"}, OwnedBy: owner}); err != nil {
		t.Fatalf("seed %s/%s: %v", ns, name, err)
	}
}

// With the key judged unusable, every read and write is refused with
// FailedPrecondition carrying the operator's reason — not a misleading
// NotFound or Internal.
func TestService_UnusableKey_RefusesOps(t *testing.T) {
	ctx := context.Background()
	unusable := &store.SecretKeyGate{}
	unusable.Set(false, "the master key in file /x cannot decrypt any stored secret (wrong key)")
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes: kb(0xA), KEKGate: unusable, SecretEncryptionEnabled: true, SecretLimits: secretLimits(),
	})
	seedUnder(t, st, kb(0xA), "default", "s", nil)
	svc := NewSecretService(st, log.GetDefaultLogger())

	wantFP := func(name string, err error) {
		t.Helper()
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("%s: code = %v, want FailedPrecondition (err=%v)", name, status.Code(err), err)
		}
		if !strings.Contains(err.Error(), "wrong key") {
			t.Fatalf("%s: message %q should carry the operator reason", name, err.Error())
		}
	}

	_, err := svc.CreateSecret(ctx, &generated.CreateSecretRequest{Secret: &generated.Secret{Name: "n", Namespace: "default", Data: map[string]string{"k": "v"}}})
	wantFP("Create", err)
	_, err = svc.GetSecret(ctx, &generated.GetSecretRequest{Namespace: "default", Name: "s"})
	wantFP("Get", err)
	_, err = svc.UpdateSecret(ctx, &generated.UpdateSecretRequest{Secret: &generated.Secret{Name: "s", Namespace: "default", Data: map[string]string{"k": "v2"}}})
	wantFP("Update", err)
	// List is the way out: with the key unusable it still returns the secret by
	// name (metadata only) and carries the reason in its status, so an operator
	// can see and delete what's there rather than being locked out.
	listResp, lerr := svc.ListSecrets(ctx, &generated.ListSecretsRequest{Namespace: "default"})
	if lerr != nil {
		t.Fatalf("List while blocked should succeed with names, got %v", lerr)
	}
	if len(listResp.Secrets) != 1 || listResp.Secrets[0].Name != "s" {
		t.Fatalf("blocked List should name the secret, got %+v", listResp.Secrets)
	}
	if !strings.Contains(listResp.Status.GetMessage(), "wrong key") {
		t.Fatalf("blocked List should carry the reason, got %q", listResp.Status.GetMessage())
	}
	_, err = svc.RevealSecret(ctx, &generated.RevealSecretRequest{Namespace: "default", Name: "s"})
	wantFP("Reveal", err)
	_, err = svc.ListSecretVersions(ctx, &generated.ListSecretVersionsRequest{Namespace: "default", Name: "s"})
	wantFP("ListVersions", err)
	_, err = svc.RollbackSecret(ctx, &generated.RollbackSecretRequest{Namespace: "default", Name: "s", ToVersion: 1})
	wantFP("Rollback", err)
}

// One unreadable secret must not hide the rest: the list succeeds and names it.
func TestService_ListPartial_Succeeds(t *testing.T) {
	ctx := context.Background()
	usable := &store.SecretKeyGate{}
	usable.Set(true, "")
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes: kb(0xA), KEKGate: usable, SecretEncryptionEnabled: true, SecretLimits: secretLimits(),
	})
	svc := NewSecretService(st, log.GetDefaultLogger())
	if _, err := svc.CreateSecret(ctx, &generated.CreateSecretRequest{Secret: &generated.Secret{Name: "readable", Namespace: "default", Data: map[string]string{"k": "v"}}, EnsureNamespace: true}); err != nil {
		t.Fatalf("create readable: %v", err)
	}
	seedUnder(t, st, kb(0xB), "default", "stranded", nil)

	resp, err := svc.ListSecrets(ctx, &generated.ListSecretsRequest{Namespace: "default"})
	if err != nil {
		t.Fatalf("ListSecrets with one unreadable = %v, want success", err)
	}
	if len(resp.Secrets) != 2 {
		t.Fatalf("list returned %d secrets, want 2", len(resp.Secrets))
	}
}

// A record written under a different key reports FailedPrecondition "cannot be
// decrypted", not NotFound — the secret exists.
func TestService_GetUndecryptable_FailedPrecondition(t *testing.T) {
	ctx := context.Background()
	usable := &store.SecretKeyGate{}
	usable.Set(true, "")
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes: kb(0xA), KEKGate: usable, SecretEncryptionEnabled: true, SecretLimits: secretLimits(),
	})
	seedUnder(t, st, kb(0xB), "default", "s", nil)
	svc := NewSecretService(st, log.GetDefaultLogger())

	_, err := svc.GetSecret(ctx, &generated.GetSecretRequest{Namespace: "default", Name: "s"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("Get undecryptable: code = %v, want FailedPrecondition", status.Code(err))
	}
	if !strings.Contains(err.Error(), "cannot be decrypted") {
		t.Fatalf("message %q should say the secret can't be decrypted", err.Error())
	}
}

// With a usable key, casting over an unreadable secret replaces it (the common
// recovery after a mid-rotation split), keeping its owner.
func TestService_UpdateReplacesUnreadable(t *testing.T) {
	ctx := context.Background()
	usable := &store.SecretKeyGate{}
	usable.Set(true, "")
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes: kb(0xA), KEKGate: usable, SecretEncryptionEnabled: true, SecretLimits: secretLimits(),
	})
	seedUnder(t, st, kb(0xB), "default", "s", &types.OwnedBy{Release: "demo", Revision: 1, Manager: types.ManagerRuneset})
	svc := NewSecretService(st, log.GetDefaultLogger())

	if _, err := svc.UpdateSecret(ctx, &generated.UpdateSecretRequest{Secret: &generated.Secret{Name: "s", Namespace: "default", Data: map[string]string{"new": "2"}}}); err != nil {
		t.Fatalf("replace unreadable via Update: %v", err)
	}
	got, err := svc.RevealSecret(ctx, &generated.RevealSecretRequest{Namespace: "default", Name: "s"})
	if err != nil {
		t.Fatalf("reveal after replace: %v", err)
	}
	if got.Secret.Data["new"] != "2" {
		t.Fatalf("data after replace = %v, want {new:2}", got.Secret.Data)
	}
}

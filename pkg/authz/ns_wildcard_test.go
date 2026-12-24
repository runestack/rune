package authz

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// seedScopedAuthorizer seeds a user whose single policy rule is scoped to
// policyNS, writing the policy through the raw store so a literal "all" scope
// (which PolicyRepo.Create now refuses) can still be planted to mimic a grant
// made before the rule existed.
func seedScopedAuthorizer(t *testing.T, policyNS string) *StoreAuthorizer {
	t.Helper()
	ctx := context.Background()
	st := store.NewTestStore()
	p := &types.Policy{Name: "p", ID: "p", Rules: []types.PolicyRule{
		{Resource: "*", Verbs: []string{"*"}, Namespace: policyNS},
	}}
	if err := st.Create(ctx, types.ResourceTypePolicy, "system", "p", p); err != nil {
		t.Fatalf("seed policy: %v", err)
	}
	u := &types.User{Name: "sub", ID: "sub", Policies: []string{"p"}}
	if err := st.Create(ctx, types.ResourceTypeUser, "system", "sub", u); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	return NewStoreAuthorizer(st)
}

func authorizes(t *testing.T, a *StoreAuthorizer, ns string) bool {
	t.Helper()
	ok, err := a.Authorize(context.Background(), "sub", "secrets", "list", ns)
	if err != nil {
		t.Fatalf("authorize ns=%q: %v", ns, err)
	}
	return ok
}

// A grant pinned to the literal namespace "all" must NOT authorize an
// every-namespace request ("all", "*" or ""): the store reads those as a
// cross-namespace scan, so only a server-wide "*"/"" grant may open them. A
// grant meant for a single namespace should never match a cross-namespace scan.
func TestAuthorize_LiteralAllGrantDoesNotOpenEveryNamespace(t *testing.T) {
	a := seedScopedAuthorizer(t, "all")
	for _, ns := range []string{"all", "*", ""} {
		if authorizes(t, a, ns) {
			t.Fatalf("an \"all\"-scoped grant authorized every-namespace request ns=%q", ns)
		}
	}
	if authorizes(t, a, "prod") {
		t.Fatal("an \"all\"-scoped grant authorized a namespace it was not scoped to")
	}
}

// A server-wide "*" grant authorizes every-namespace requests and any specific
// namespace — the documented spelling for access across all namespaces.
func TestAuthorize_StarGrantIsServerWide(t *testing.T) {
	a := seedScopedAuthorizer(t, "*")
	for _, ns := range []string{"all", "*", "", "prod"} {
		if !authorizes(t, a, ns) {
			t.Fatalf("a \"*\" grant failed to authorize ns=%q", ns)
		}
	}
}

// A grant pinned to a real namespace authorizes that namespace only, never an
// every-namespace request.
func TestAuthorize_NamedGrantIsScoped(t *testing.T) {
	a := seedScopedAuthorizer(t, "prod")
	if !authorizes(t, a, "prod") {
		t.Fatal("a \"prod\" grant failed to authorize \"prod\"")
	}
	for _, ns := range []string{"all", "*", "staging"} {
		if authorizes(t, a, ns) {
			t.Fatalf("a \"prod\" grant authorized ns=%q", ns)
		}
	}
}

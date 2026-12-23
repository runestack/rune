package repos

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// A policy rule scoped to the literal namespace "all" is refused on create and
// update: the store reads "all" as every namespace, so the grant would not be
// limited to one. "*" (the spelling that means every namespace) is allowed.
func TestPolicyCreate_RejectsAllNamespaceScope(t *testing.T) {
	ctx := context.Background()
	r := NewPolicyRepo(store.NewTestStore())

	err := r.Create(ctx, &types.Policy{Name: "p", Rules: []types.PolicyRule{
		{Resource: "*", Verbs: []string{"get"}, Namespace: "all"},
	}})
	if err == nil {
		t.Fatal("Create accepted a rule scoped to \"all\"")
	}

	if err := r.Create(ctx, &types.Policy{Name: "q", Rules: []types.PolicyRule{
		{Resource: "*", Verbs: []string{"get"}, Namespace: "*"},
	}}); err != nil {
		t.Fatalf("Create rejected a \"*\"-scoped rule: %v", err)
	}

	if err := r.Update(ctx, &types.Policy{Name: "q", Rules: []types.PolicyRule{
		{Resource: "*", Verbs: []string{"get"}, Namespace: "all"},
	}}); err == nil {
		t.Fatal("Update accepted a rule scoped to \"all\"")
	}
}

// "all" and "*" are reserved as namespace names, since the store reads either as
// every namespace — a real namespace by that name could never be addressed on
// its own, and a grant scoped to it would span the whole store.
func TestNamespaceCreate_ReservesAllAndStar(t *testing.T) {
	ctx := context.Background()
	r := NewNamespaceRepo(store.NewTestStore())
	for _, name := range []string{"all", "*"} {
		if err := r.Create(ctx, &types.Namespace{Name: name}); err == nil {
			t.Fatalf("Create accepted reserved namespace %q", name)
		}
	}
	// A real name still works.
	if err := r.Create(ctx, &types.Namespace{Name: "prod"}); err != nil {
		t.Fatalf("Create rejected a valid namespace: %v", err)
	}
}

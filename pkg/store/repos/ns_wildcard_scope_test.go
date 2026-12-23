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

// A namespace that was created as "all" before the name was reserved must stay
// updatable and deletable, so an operator can clean it up. Only Create refuses
// the name; the built-ins (system/default) stay protected everywhere.
func TestNamespaceUpdateDelete_AllowLegacyAllName(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	r := NewNamespaceRepo(st)

	// Plant a namespace named "all" through the raw store (Create refuses it now).
	if err := st.Create(ctx, types.ResourceTypeNamespace, "system", "all", &types.Namespace{Name: "all"}); err != nil {
		t.Fatalf("plant legacy namespace: %v", err)
	}

	if err := r.Update(ctx, &types.Namespace{Name: "all"}); err != nil {
		t.Fatalf("Update of a legacy \"all\" namespace should be allowed: %v", err)
	}
	if err := r.Delete(ctx, "all"); err != nil {
		t.Fatalf("Delete of a legacy \"all\" namespace should be allowed: %v", err)
	}

	// The built-ins remain protected.
	for _, name := range []string{"system", "default"} {
		if err := r.Delete(ctx, name); err == nil {
			t.Fatalf("Delete accepted built-in namespace %q", name)
		}
	}
}

// The built-in namespaces system and default can be neither updated nor deleted.
// This guard is easy to drop unnoticed, so pin it directly.
func TestNamespace_BuiltinsCannotBeModifiedOrDeleted(t *testing.T) {
	ctx := context.Background()
	r := NewNamespaceRepo(store.NewTestStore())
	for _, name := range []string{"system", "default"} {
		if err := r.Update(ctx, &types.Namespace{Name: name}); err == nil {
			t.Errorf("Update accepted built-in namespace %q", name)
		}
		if err := r.Delete(ctx, name); err == nil {
			t.Errorf("Delete accepted built-in namespace %q", name)
		}
	}
}

// Reconciling or editing a policy that already carries a legacy "all" rule must
// not fail: only a NEWLY introduced "all"-scoped rule is refused on update.
func TestPolicyUpdate_ToleratesPreexistingAllRule(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	r := NewPolicyRepo(st)

	// Plant a policy with an "all"-scoped rule directly (Create would refuse it).
	if err := st.Create(ctx, types.ResourceTypePolicy, "system", "legacy", &types.Policy{
		Name: "legacy", Rules: []types.PolicyRule{{Resource: "secrets", Verbs: []string{"get"}, Namespace: "all"}},
	}); err != nil {
		t.Fatalf("plant legacy policy: %v", err)
	}

	// Updating it while keeping the legacy rule (and adding a valid one) is fine.
	if err := r.Update(ctx, &types.Policy{Name: "legacy", Rules: []types.PolicyRule{
		{Resource: "secrets", Verbs: []string{"get"}, Namespace: "all"},
		{Resource: "services", Verbs: []string{"get"}, Namespace: "*"},
	}}); err != nil {
		t.Fatalf("Update should tolerate a pre-existing \"all\" rule: %v", err)
	}

	// But a NEW "all" rule, on a resource that had none, is still refused.
	if err := r.Update(ctx, &types.Policy{Name: "legacy", Rules: []types.PolicyRule{
		{Resource: "secrets", Verbs: []string{"get"}, Namespace: "all"},
		{Resource: "volumes", Verbs: []string{"get"}, Namespace: "all"},
	}}); err == nil {
		t.Fatal("Update accepted a newly introduced \"all\" rule")
	}
}

package server

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// WarnLegacyAllScopedPolicies warns once for a policy that still has a rule
// scoped to the literal "all" (now inert), and stays silent for "*" and real
// namespace names.
func TestWarnLegacyAllScopedPolicies(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	// Planted through the raw store: PolicyRepo.Create now refuses an "all" scope.
	_ = st.Create(ctx, types.ResourceTypePolicy, "system", "legacy", &types.Policy{
		Name: "legacy", Rules: []types.PolicyRule{{Resource: "*", Verbs: []string{"get"}, Namespace: "all"}},
	})
	_ = st.Create(ctx, types.ResourceTypePolicy, "system", "fine", &types.Policy{
		Name: "fine", Rules: []types.PolicyRule{{Resource: "*", Verbs: []string{"get"}, Namespace: "*"}},
	})

	logger := log.NewTestLogger()
	WarnLegacyAllScopedPolicies(ctx, st, logger)

	warns := 0
	sawPolicy := ""
	for _, e := range logger.GetEntries() {
		if e.Level != log.WarnLevel {
			continue
		}
		warns++
		for _, f := range e.Fields {
			if f.Key == "policy" {
				sawPolicy, _ = f.Value.(string)
			}
		}
	}
	if warns != 1 {
		t.Fatalf("want exactly 1 warning (only the \"all\" policy), got %d", warns)
	}
	if sawPolicy != "legacy" {
		t.Fatalf("warning named policy %q, want \"legacy\"", sawPolicy)
	}
}

// WarnLegacyAllNamespaces warns for a namespace literally named "all" (or "*"),
// which can no longer be addressed on its own, and stays silent for real names.
func TestWarnLegacyAllNamespaces(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	// Planted through the raw store: NamespaceRepo.Create refuses these names.
	_ = st.Create(ctx, types.ResourceTypeNamespace, "system", "all", &types.Namespace{Name: "all"})
	_ = st.Create(ctx, types.ResourceTypeNamespace, "system", "prod", &types.Namespace{Name: "prod"})

	logger := log.NewTestLogger()
	WarnLegacyAllNamespaces(ctx, st, logger)

	warns := 0
	sawNamespace := ""
	for _, e := range logger.GetEntries() {
		if e.Level != log.WarnLevel {
			continue
		}
		warns++
		for _, f := range e.Fields {
			if f.Key == "namespace" {
				sawNamespace, _ = f.Value.(string)
			}
		}
	}
	if warns != 1 {
		t.Fatalf("want exactly 1 warning (only the \"all\" namespace), got %d", warns)
	}
	if sawNamespace != "all" {
		t.Fatalf("warning named namespace %q, want \"all\"", sawNamespace)
	}
}

// A built-in policy that carries a legacy "all" rule must still reconcile: when
// SeedBuiltinPolicies merges newly-added built-in rules into it, the Update must
// not be refused by the "all"-scope rule, or runed would fail to start.
func TestSeedBuiltinPolicies_ToleratesLegacyAllRuleOnMerge(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	// A built-in "readwrite" as it might sit on a dev store: a legacy "all" rule,
	// and missing the rules the current built-in defines (so the merge changes it
	// and calls Update).
	if err := st.Create(ctx, types.ResourceTypePolicy, "system", "readwrite", &types.Policy{
		Name: "readwrite", Builtin: true,
		Rules: []types.PolicyRule{{Resource: "secrets", Verbs: []string{"get"}, Namespace: "all"}},
	}); err != nil {
		t.Fatalf("plant legacy built-in: %v", err)
	}

	if err := SeedBuiltinPolicies(ctx, st); err != nil {
		t.Fatalf("SeedBuiltinPolicies must tolerate a legacy \"all\" rule on merge, got: %v", err)
	}
}

// seedAndWarn is what Prepare runs at startup: it must emit the legacy warnings
// (this is the wiring that would otherwise go unverified) and seed cleanly.
func TestSeedAndWarn_EmitsLegacyWarnings(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	_ = st.Create(ctx, types.ResourceTypePolicy, "system", "legacy", &types.Policy{
		Name: "legacy", Rules: []types.PolicyRule{{Resource: "*", Verbs: []string{"get"}, Namespace: "all"}},
	})
	_ = st.Create(ctx, types.ResourceTypeNamespace, "system", "all", &types.Namespace{Name: "all"})

	logger := log.NewTestLogger()
	if err := seedAndWarn(ctx, st, logger); err != nil {
		t.Fatalf("seedAndWarn: %v", err)
	}

	sawPolicyWarn, sawNamespaceWarn := false, false
	for _, e := range logger.GetEntries() {
		if e.Level != log.WarnLevel {
			continue
		}
		for _, f := range e.Fields {
			switch f.Key {
			case "policy":
				if v, _ := f.Value.(string); v == "legacy" {
					sawPolicyWarn = true
				}
			case "namespace":
				if v, _ := f.Value.(string); v == "all" {
					sawNamespaceWarn = true
				}
			}
		}
	}
	if !sawPolicyWarn {
		t.Error("seedAndWarn did not warn about the legacy \"all\" policy")
	}
	if !sawNamespaceWarn {
		t.Error("seedAndWarn did not warn about the legacy \"all\" namespace")
	}
}

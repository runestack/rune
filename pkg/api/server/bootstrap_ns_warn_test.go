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

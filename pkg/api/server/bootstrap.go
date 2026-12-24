package server

import (
	"context"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// SeedBuiltinNamespaces ensures the built-in namespaces exist (idempotent).
func SeedBuiltinNamespaces(ctx context.Context, st store.Store) error {
	nsRepo := repos.NewNamespaceRepo(st)
	builtins := []types.Namespace{
		{Name: "system"},
		{Name: "default"},
	}
	for i := range builtins {
		name := builtins[i].Name
		if _, err := nsRepo.Get(ctx, name); err == nil {
			continue
		}
		err := nsRepo.CreateBuiltIns(ctx, &builtins[i])
		if err != nil {
			return err
		}
	}
	return nil
}

// WarnLegacyAllScopedPolicies logs a warning for each policy that still has a
// rule scoped to the literal namespace "all". Such a grant now matches nothing
// — the store reads "all" as every namespace, and an every-namespace request is
// authorized only by a server-wide "*"/"" rule — so it is inert until rewritten
// as "*" (every namespace) or a real namespace name. New policies with an "all"
// scope are refused at write time; this catches ones stored before that.
func WarnLegacyAllScopedPolicies(ctx context.Context, st store.Store, logger log.Logger) {
	pr := repos.NewPolicyRepo(st)
	policies, err := pr.List(ctx)
	if err != nil {
		logger.Warn("Could not scan policies for \"all\"-scoped rules", log.Err(err))
		return
	}
	for i := range policies {
		for _, rule := range policies[i].Rules {
			if rule.Namespace == "all" {
				logger.Warn("Policy has a rule scoped to namespace \"all\", which no longer grants anything; rewrite it as \"*\" for every namespace, or a real namespace name",
					log.Str("policy", policies[i].Name))
				break
			}
		}
	}
}

// seedAndWarn seeds the built-in namespaces and policies, then warns about any
// policy or namespace still tied to the literal name "all" (or "*"), which no
// longer grants or addresses anything. Split out of Prepare so the sequence —
// in particular, that the warnings run at startup — is testable without
// standing up the orchestrator and runners.
func seedAndWarn(ctx context.Context, st store.Store, logger log.Logger) error {
	if err := SeedBuiltinNamespaces(ctx, st); err != nil {
		logger.Error("Failed to seed builtin namespaces", log.Err(err))
		return err
	}
	if err := SeedBuiltinPolicies(ctx, st); err != nil {
		logger.Error("Failed to seed builtin policies", log.Err(err))
		return err
	}
	WarnLegacyAllScopedPolicies(ctx, st, logger)
	WarnLegacyAllNamespaces(ctx, st, logger)
	return nil
}

// WarnLegacyAllNamespaces logs a warning for a namespace literally named "all"
// or "*". Either could be created before those names were reserved, and can no
// longer be addressed on its own — the store reads both as every namespace — so
// it should be deleted. Creating one is refused going forward.
func WarnLegacyAllNamespaces(ctx context.Context, st store.Store, logger log.Logger) {
	nr := repos.NewNamespaceRepo(st)
	namespaces, err := nr.List(ctx)
	if err != nil {
		logger.Warn("Could not scan namespaces for reserved wildcard names", log.Err(err))
		return
	}
	for _, ns := range namespaces {
		if ns.Name == "all" || ns.Name == "*" {
			logger.Warn("Namespace has a reserved wildcard name and can no longer be addressed on its own; delete it",
				log.Str("namespace", ns.Name))
		}
	}
}

// SeedBuiltinPolicies ensures the built-in policies exist (idempotent).
func SeedBuiltinPolicies(ctx context.Context, st store.Store) error {
	pr := repos.NewPolicyRepo(st)
	builtins := []types.Policy{
		{Name: "root", Description: "Full access", Builtin: true, Rules: []types.PolicyRule{{Resource: "*", Verbs: []string{"*"}, Namespace: "*"}}},
		{Name: "admin", Description: "Full access", Builtin: true, Rules: []types.PolicyRule{{Resource: "*", Verbs: []string{"*"}, Namespace: "*"}}},
		// readwrite intentionally does NOT include `reveal` on secrets — that
		// requires admin or an explicit policy. It does include the metadata
		// surface (`get`, `list`) which no longer returns plaintext as of dev.33.
		{Name: "readwrite", Description: "Read/write typical ops", Builtin: true, Rules: []types.PolicyRule{
			{Resource: "*", Verbs: []string{"get", "list", "watch", "create", "update", "delete", "scale", "exec"}, Namespace: "*"},
			// Dashboard access (RUNE-200). The wildcard rule above omits the
			// `access` verb, so grant it explicitly on the synthetic `ui`
			// resource. admin/root get it via their "*"/"*" rule; `cast`
			// (CI tokens) deliberately does not.
			{Resource: "ui", Verbs: []string{"access"}, Namespace: "*"},
		}},
		{Name: "readonly", Description: "Read-only", Builtin: true, Rules: []types.PolicyRule{
			{Resource: "*", Verbs: []string{"get", "list", "watch"}, Namespace: "*"},
			{Resource: "ui", Verbs: []string{"access"}, Namespace: "*"}, // dashboard access (RUNE-200)
		}},
		// `cast` is the minimum permission set needed by `rune cast`:
		// it can create/update/scale services and the configmaps, secrets
		// and volumes they reference, read instances/logs to confirm
		// rollout, and get/create namespaces (so --create-namespace works).
		// It cannot delete anything or exec into services, so a cast that
		// would prune a resource is denied. Designed for CI tokens.
		{Name: "cast", Description: "Cast services (CI deploy)", Builtin: true, Rules: []types.PolicyRule{
			{Resource: "services", Verbs: []string{"get", "list", "create", "update", "scale"}, Namespace: "*"},
			{Resource: "instances", Verbs: []string{"get", "list", "watch"}, Namespace: "*"},
			{Resource: "configmaps", Verbs: []string{"get", "list", "create", "update"}, Namespace: "*"},
			{Resource: "secrets", Verbs: []string{"get", "list", "create", "update"}, Namespace: "*"},
			{Resource: "volumes", Verbs: []string{"get", "list", "create", "update"}, Namespace: "*"},
			{Resource: "namespaces", Verbs: []string{"get", "list", "create"}, Namespace: "*"},
			// `rune cast` always goes through ReleaseService now (every cast is a
			// release revision), so the minimum cast permission must include the
			// release verbs: Plan (get), Cast (create), ListReleases (list). Without
			// this, `--permissions cast` — the recommended CI scope — cannot deploy.
			// `delete` (uninstall) is deliberately excluded; it isn't part of cast.
			{Resource: "releases", Verbs: []string{"get", "list", "create"}, Namespace: "*"},
			{Resource: "logs", Verbs: []string{"get"}, Namespace: "*"},
			{Resource: "auth", Verbs: []string{"get"}, Namespace: "*"},
		}},
	}
	for i := range builtins {
		desired := builtins[i]
		existing, err := pr.Get(ctx, desired.Name)
		if err != nil {
			// Not present yet — create it.
			if err := pr.Create(ctx, &builtins[i]); err != nil {
				return err
			}
			continue
		}
		// Already present. Reconcile so newly-added built-in rules (e.g. the
		// RUNE-200 `ui:access` grant on readonly/readwrite) reach clusters that
		// bootstrapped before the rule existed — otherwise the idempotent skip
		// would leave those users permanently without the new permission. We
		// only ADD missing (resource, verb) grants to built-in policies; we
		// never remove rules, so operator-tightened custom policies are
		// untouched (they aren't built-ins anyway).
		if !existing.Builtin {
			continue
		}
		if mergePolicyRules(existing, desired.Rules) {
			if err := pr.Update(ctx, existing); err != nil {
				return err
			}
		}
	}
	return nil
}

// mergePolicyRules adds any (resource, namespace, verb) grant from want that is
// missing on have, mutating have in place. It returns true if have changed.
// Verbs are merged into an existing matching (resource, namespace) rule; a
// wholly new (resource, namespace) rule is appended.
func mergePolicyRules(have *types.Policy, want []types.PolicyRule) bool {
	changed := false
	for _, wr := range want {
		idx := -1
		for i := range have.Rules {
			if have.Rules[i].Resource == wr.Resource && have.Rules[i].Namespace == wr.Namespace {
				idx = i
				break
			}
		}
		if idx == -1 {
			have.Rules = append(have.Rules, wr)
			changed = true
			continue
		}
		for _, wv := range wr.Verbs {
			if !containsString(have.Rules[idx].Verbs, wv) {
				have.Rules[idx].Verbs = append(have.Rules[idx].Verbs, wv)
				changed = true
			}
		}
	}
	return changed
}

func containsString(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

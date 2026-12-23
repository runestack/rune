package ingressctl

import (
	"context"
	"testing"

	"github.com/runestack/rune/internal/agent/dataplane"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// countingApplier wraps the real router so a test can assert a single swap while
// still reading the live, stamped route table through Match.
type countingApplier struct {
	inner *ingress.Router
	calls int
}

func (c *countingApplier) Apply(routes []ingress.Route) {
	c.calls++
	c.inner.Apply(routes)
}

// A plain route that shares a host with a clientCert route must carry
// HostRequiresClientCert, and it must arrive in the same Router.Apply as every
// other route — there is no separate publish that could be a step behind. The
// requirement is derived in Router.Apply, so it holds even when the clientCert
// service is reconciled after its plain sibling.
func TestReconcile_StampsHostRequirementOnPlainSibling(t *testing.T) {
	const host = "shared.example.com"
	st := store.NewTestStore()
	repo := repos.NewSecretRepo(st,
		repos.WithKEKBytes(make([]byte, 32)),
		repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	reg := ingress.NewClientCARegistry()
	rt := ingress.NewRouter()
	rec := &countingApplier{inner: rt}
	c := New(Config{Store: st, Router: rec, Secrets: repo, ClientCAs: reg, Cache: dataplane.NewCache()})

	// Seed the plain sibling first and the clientCert service second, so the stamp
	// must cover routes regardless of the order they were built in. Distinct paths
	// so Match can target each route on the shared host.
	seedService(t, st, exposedService("web", "pub", host, 8080, types.ServiceExpose{Path: "/pub"}))
	seedService(t, st, exposedService("prod", "api", host, 8080,
		types.ServiceExpose{Path: "/secure", ClientCert: &types.ExposeClientCert{CASecret: "ca"}}))
	c.reconcile(context.Background())

	if rec.calls != 1 {
		t.Fatalf("Apply called %d times, want 1", rec.calls)
	}
	plain, ok := rt.Match(host, "/pub")
	if !ok || plain.Service != "pub" {
		t.Fatalf("no plain route for 'pub' on %s (got %q, ok=%v)", host, plain.Service, ok)
	}
	cc, ok := rt.Match(host, "/secure")
	if !ok || cc.Service != "api" {
		t.Fatalf("no clientCert route for 'api' on %s (got %q, ok=%v)", host, cc.Service, ok)
	}
	if plain.RequireClientCert {
		t.Error("plain sibling must not declare clientCert itself")
	}
	if !plain.HostRequiresClientCert {
		t.Error("plain sibling on a clientCert host must be stamped HostRequiresClientCert")
	}
	if !cc.RequireClientCert || !cc.HostRequiresClientCert {
		t.Errorf("clientCert route: RequireClientCert=%v HostRequiresClientCert=%v, want both true", cc.RequireClientCert, cc.HostRequiresClientCert)
	}
}

package ingressctl

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
)

func countMsg(tl *log.TestLogger, sub string) int {
	n := 0
	for _, e := range tl.GetEntries() {
		if strings.Contains(e.Message, sub) {
			n++
		}
	}
	return n
}

// The shared-host warning must fire even when two specs spell the same host with
// different case: hosts are case-insensitive, so a plain route on "h.example.com"
// still inherits the client-cert requirement of a clientCert route on
// "H.example.com".
func TestReconcile_SharedHostWarningIsCaseInsensitive(t *testing.T) {
	c, st, _, _, _ := reconcileController(t)
	tl := log.NewTestLogger()
	c.cfg.Logger = tl

	seedService(t, st, exposedService("prod", "api", "H.example.com", 8080,
		types.ServiceExpose{ClientCert: &types.ExposeClientCert{CASecret: "ca"}}))
	seedService(t, st, exposedService("web", "pub", "h.example.com", 8080,
		types.ServiceExpose{}))
	c.reconcile(context.Background())

	if countMsg(tl, "shares a host") != 1 {
		t.Fatal("shared-host warning must fire when the two specs differ only in host case")
	}
}

// The shared-host warning fires once per overlap, not on every reconcile: the
// reconciler ticks constantly, so repeating the line each pass would bury the
// journal. It fires again only if the overlap clears and returns.
func TestReconcile_SharedHostWarningFiresOncePerOverlap(t *testing.T) {
	c, st, _, _, _ := reconcileController(t)
	tl := log.NewTestLogger()
	c.cfg.Logger = tl

	seedService(t, st, exposedService("prod", "api", "app.example.com", 8080,
		types.ServiceExpose{ClientCert: &types.ExposeClientCert{CASecret: "ca"}}))
	seedService(t, st, exposedService("web", "pub", "app.example.com", 8080,
		types.ServiceExpose{}))
	for i := 0; i < 3; i++ {
		c.reconcile(context.Background())
	}

	if n := countMsg(tl, "shares a host"); n != 1 {
		t.Fatalf("shared-host warning fired %d times across 3 reconciles, want 1", n)
	}
}

// The shared-host check (and so the warning) normalizes the host exactly as the
// router and gate do: a port suffix and one leading dot are stripped, not just
// case. A clientCert route on ".App.Example.com:8443" and a plain route on
// "app.example.com" are one host, and the warning names the normalized form.
func TestReconcile_SharedHostWarningNormalizesPortAndLeadingDot(t *testing.T) {
	c, st, _, _, _ := reconcileController(t)
	tl := log.NewTestLogger()
	c.cfg.Logger = tl

	seedService(t, st, exposedService("prod", "api", ".App.Example.com:8443", 8080,
		types.ServiceExpose{ClientCert: &types.ExposeClientCert{CASecret: "ca"}}))
	seedService(t, st, exposedService("web", "pub", "app.example.com", 8080,
		types.ServiceExpose{}))
	c.reconcile(context.Background())

	if countMsg(tl, "shares a host") != 1 {
		t.Fatal("shared-host warning must fire across port/leading-dot spellings of one host")
	}
	var got string
	for _, e := range tl.GetEntries() {
		if !strings.Contains(e.Message, "shares a host") {
			continue
		}
		for _, f := range e.Fields {
			if f.Key == "host" {
				got = fmt.Sprintf("%v", f.Value)
			}
		}
	}
	if got != "app.example.com" {
		t.Fatalf("warning host = %q, want normalized %q", got, "app.example.com")
	}
}

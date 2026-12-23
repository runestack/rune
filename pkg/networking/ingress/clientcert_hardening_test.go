package ingress

import (
	"crypto/x509"
	"net/http"
	"testing"
	"time"
)

// The chain pre-filter must not run an unbounded number of signature
// checks. Many CAs can share one subject name, so a client naming that name as
// its issuer would otherwise force a signature check against every same-named CA
// — turning one connection into seconds of CPU. The per-connection budget caps
// it, and running out is fail-safe (reported as not-signed, so the chain fails
// to build rather than being trusted).
func TestSignedByAny_BudgetCapsSignatureChecks(t *testing.T) {
	const n = 12
	cas := make([]*x509.Certificate, n)
	var signer *testCA
	for i := range cas {
		signer = newTestCA(t, "shared-ca") // same subject name, distinct keys
		cas[i] = signer.cert
	}
	leaf := signer.clientCert(t, "client").Leaf // signed only by the last CA

	if !signedByAny(leaf, cas, newSigBudget()) {
		t.Fatal("full budget: should find the real signer among same-named CAs")
	}
	// A budget smaller than the real signer's position must stop early and report
	// not-signed, having spent exactly the budget (not kept checking).
	b := &sigBudget{remaining: 3}
	if signedByAny(leaf, cas, b) {
		t.Fatal("exhausted budget: must report not-signed, not keep checking")
	}
	if b.remaining != 0 {
		t.Fatalf("spent %d of the budget, want all 3", 3-b.remaining)
	}
}

// A plain route on a host that also has a clientCert route must fail closed
// (503) when no CA pool is loaded, never be served without a certificate: a
// declared host keeps its sibling plain route requiring a certificate even when
// the pool is missing or withdrawn.
func TestTargetFor_PlainSiblingFailsClosedWhenDeclaredButNoPool(t *testing.T) {
	const host = "app.example.com"
	reg := NewClientCARegistry()

	// The route carries the host requirement (hostRequiresClientCert=true); no pool
	// is loaded for the host yet.
	tgt := reg.targetFor("prod", "pub", host, false, true)
	if !tgt.required || tgt.hasPool {
		t.Fatalf("declared host, no pool: required=%v hasPool=%v, want required with no pool", tgt.required, tgt.hasPool)
	}
	if code, allow := mtlsGate("https", tgt, true, func() bool { return true }); allow || code != http.StatusServiceUnavailable {
		t.Fatalf("gate: got (%d, allow=%v), want 503 fail-closed", code, allow)
	}

	// A host with no clientCert declaration anywhere needs no certificate.
	if other := reg.targetFor("prod", "pub", "open.example.com", false, false); other.required {
		t.Fatal("undeclared host: a plain route must not require a certificate")
	}

	// Once a pool loads for the host, the sibling verifies against the union.
	reg.SetService("prod", "api", host, []*x509.Certificate{newTestCA(t, "ca").cert})
	if loaded := reg.targetFor("prod", "pub", host, false, true); !loaded.required || !loaded.hasPool {
		t.Fatalf("pool loaded: required=%v hasPool=%v, want required with pool", loaded.required, loaded.hasPool)
	}
}

// A nil registry (no client-CA store wired at all) still fails closed: a route
// that requires a client certificate, whether by its own clientCert or because a
// sibling makes the host require one, gets 503 rather than being served
// unauthenticated. A route on an unprotected host needs no certificate.
func TestTargetFor_NilRegistryFailsClosed(t *testing.T) {
	var reg *ClientCARegistry // no registry at all

	// The route's own clientCert.
	if tgt := reg.targetFor("prod", "api", "app.example.com", true, false); !tgt.required || tgt.hasPool {
		t.Fatalf("nil reg, route requires cert: required=%v hasPool=%v, want required with no pool", tgt.required, tgt.hasPool)
	}

	// A plain sibling carrying only the host requirement.
	tgt := reg.targetFor("prod", "pub", "app.example.com", false, true)
	if !tgt.required || tgt.hasPool {
		t.Fatalf("nil reg, host requires cert: required=%v hasPool=%v, want required with no pool", tgt.required, tgt.hasPool)
	}
	if code, allow := mtlsGate("https", tgt, true, func() bool { return true }); allow || code != http.StatusServiceUnavailable {
		t.Fatalf("gate: got (%d, allow=%v), want 503 fail-closed", code, allow)
	}

	// No clientCert anywhere on the host: no certificate required.
	if other := reg.targetFor("prod", "pub", "open.example.com", false, false); other.required {
		t.Fatal("nil reg, unprotected host: a route must not require a certificate")
	}
}

// The cached expiry is the earliest NotAfter across the whole verified
// chain, not the leaf's — otherwise a cached success would outlive an expired
// intermediate on a long-lived connection.
func TestEarliestNotAfter_MinAcrossChain(t *testing.T) {
	now := time.Now()
	leaf := &x509.Certificate{NotAfter: now.Add(72 * time.Hour)}
	inter := &x509.Certificate{NotAfter: now.Add(2 * time.Hour)} // expires first
	root := &x509.Certificate{NotAfter: now.Add(240 * time.Hour)}
	if got := earliestNotAfter([]*x509.Certificate{leaf, inter, root}); !got.Equal(inter.NotAfter) {
		t.Fatalf("earliestNotAfter = %v, want the intermediate's %v", got, inter.NotAfter)
	}
}

// The per-connection verification cache carries one shared signature-check
// budget, so the bound holds across every verification on a connection (all its
// pools and HTTP/2 streams), not per request. If the cache were not attached per
// connection (ConnContext), each request would get a fresh budget and the bound
// would not hold across a connection.
func TestConnVerify_CarriesSharedBudget(t *testing.T) {
	cv := newConnVerify()
	if cv.budget == nil {
		t.Fatal("per-connection cache must carry a signature-check budget")
	}
	if cv.budget.remaining != maxConnSigChecks {
		t.Fatalf("budget = %d, want %d", cv.budget.remaining, maxConnSigChecks)
	}
	// Spending persists on the one instance handed to every verification.
	cv.budget.spend()
	if cv.budget.remaining != maxConnSigChecks-1 {
		t.Fatal("spending from the connection budget must persist across verifications")
	}
}

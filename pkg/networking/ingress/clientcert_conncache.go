package ingress

import (
	"context"
	"crypto/x509"
	"sync"
	"time"
)

// connVerifyCtxKey is the context key under which each connection carries its
// client-cert verification cache (installed by the HTTPS server's ConnContext).
type connVerifyCtxKey struct{}

// connVerify caches, per connection, whether the presented client certificate
// authorizes against a given CA pool. One TLS connection carries many requests
// — keep-alive or concurrent HTTP/2 streams — and the handshake no longer
// verifies the chain (it only requests one), so without this the gate would
// re-run x509 chain-building on every request. A client could then force that
// cost repeatedly by padding the chain or choosing a slow key. Verifying once
// per pool and sharing the result bounds the cost to once per connection.
//
// The cache is keyed on the CertPool pointer the route authorizes against. The
// registry builds a fresh pool on every CA change (SetService / ForgetService
// rebuild it), so a swap — rotation, a secret recreated at version 1, a route
// that now resolves to a different host's union — yields a new pointer and a
// cache miss, never a revived stale answer. The lock is held across the
// verification so concurrent streams share one computation. Refusals are cached
// too (same cost either way). The stored expiry is the earliest NotAfter across
// the verified chain, re-checked on every hit, so a cached success never
// outlives any certificate in its chain on a long-lived connection.
type connVerify struct {
	mu     sync.Mutex
	byPool map[*x509.CertPool]verifyResult
	// budget is the connection's shared allowance of chain-pre-filter signature
	// checks, spent across every verification on the connection (all its pools and
	// streams). It is touched only inside verify (under mu), so it needs no lock of
	// its own.
	budget *sigBudget
}

type verifyResult struct {
	ok     bool
	expiry time.Time // earliest NotAfter in the verified chain; meaningful when ok
}

func newConnVerify() *connVerify {
	return &connVerify{byPool: map[*x509.CertPool]verifyResult{}, budget: newSigBudget()}
}

// budgetSpent reports whether this connection's shared signature-check budget is
// exhausted. A refusal on an exhausted connection can't be recovered on the same
// connection — the budget stays spent and the negative result is cached — so the
// gate asks the client to reconnect ("Connection: close"); whether a fresh
// connection then succeeds depends on why the budget ran out (see maxConnSigChecks).
func (c *connVerify) budgetSpent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.budget != nil && c.budget.remaining <= 0
}

// verify returns the authorization result for pool, computing it with do() on a
// miss and caching it. do() must perform the real x509 verification against
// pool and return whether it passed and the chain's earliest NotAfter.
func (c *connVerify) verify(pool *x509.CertPool, do func() (bool, time.Time)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.byPool[pool]; ok {
		if !r.ok {
			return false
		}
		if time.Now().Before(r.expiry) {
			return true
		}
		// A certificate in the chain expired on this connection; re-verify.
	}
	ok, expiry := do()
	c.byPool[pool] = verifyResult{ok: ok, expiry: expiry}
	return ok
}

// connVerifyFrom returns the connection's verification cache, or nil if none is
// attached (e.g. a non-HTTPS path, where the gate refuses before verifying).
func connVerifyFrom(ctx context.Context) *connVerify {
	v, _ := ctx.Value(connVerifyCtxKey{}).(*connVerify)
	return v
}

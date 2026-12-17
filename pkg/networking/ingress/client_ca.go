package ingress

import (
	"crypto/tls"
	"crypto/x509"
	"sync"
)

// ClientCARegistry holds the per-host client-CA pools that drive inbound
// mTLS. The ingress controller writes entries (resolved from each exposed
// service's clientCert.caSecret); the TLS listener reads them at handshake
// time via ConfigFor. Concurrency-safe; reads are the hot path (every
// handshake to an mTLS host), writes happen on reconcile.
//
// A host with an entry requires + verifies a client cert against its pool.
// A host with no entry uses the default config (no client auth) — so
// removing clientCert from a service disables mTLS on the next reconcile.
type ClientCARegistry struct {
	mu     sync.RWMutex
	byHost map[string]*x509.CertPool
}

// NewClientCARegistry returns an empty registry.
func NewClientCARegistry() *ClientCARegistry {
	return &ClientCARegistry{byHost: map[string]*x509.CertPool{}}
}

// Set installs (or replaces) the client-CA pool for host. host is
// normalized to match handshake SNI lookups.
func (r *ClientCARegistry) Set(host string, pool *x509.CertPool) {
	h := normalizeHost(host)
	if h == "" || pool == nil {
		return
	}
	r.mu.Lock()
	r.byHost[h] = pool
	r.mu.Unlock()
}

// Forget removes any client-CA pool for host (disabling mTLS for it).
func (r *ClientCARegistry) Forget(host string) {
	r.mu.Lock()
	delete(r.byHost, normalizeHost(host))
	r.mu.Unlock()
}

// pool returns the client-CA pool for host, ok=false when none.
func (r *ClientCARegistry) pool(host string) (*x509.CertPool, bool) {
	r.mu.RLock()
	p, ok := r.byHost[normalizeHost(host)]
	r.mu.RUnlock()
	return p, ok
}

// HasPool reports whether a client-CA pool is registered for host. The
// listener uses this to fail closed: a route that requires mTLS but has no
// pool loaded (e.g. a misconfigured caSecret) must be refused, not served
// unauthenticated. Nil-safe.
func (r *ClientCARegistry) HasPool(host string) bool {
	if r == nil {
		return false
	}
	_, ok := r.pool(host)
	return ok
}

// ConfigFor implements the per-SNI branch of tls.Config.GetConfigForClient.
// Client-cert verification is negotiated during the handshake — before the
// HTTP Host header exists — so the only routing signal is SNI. When the SNI
// host has a registered CA pool, return a clone of base that requires and
// verifies a client cert against it; otherwise return nil so the TLS stack
// keeps using base (no client auth). base must carry GetCertificate so the
// clone still serves the server cert.
//
// The handshake config is keyed by SNI, which need not equal the request Host,
// so each request is authorized against its Host's pool — see Verify and the
// listener's mtlsGate.
func (r *ClientCARegistry) ConfigFor(hello *tls.ClientHelloInfo, base *tls.Config) *tls.Config {
	if r == nil || hello == nil || base == nil {
		return nil
	}
	pool, ok := r.pool(hello.ServerName)
	if !ok {
		return nil
	}
	c := base.Clone()
	c.ClientCAs = pool
	c.ClientAuth = tls.RequireAndVerifyClientCert
	return c
}

// Verify reports whether the client chain presented on a request
// authenticates against host's registered CA pool. It returns false when no
// pool is registered for host (the caller fails closed with 503 separately via
// HasPool) and when the chain does not validate. Nil-safe. This is the check
// that actually authorizes an mTLS request: the handshake's own verification
// is selected by SNI, which need not equal the request Host.
func (r *ClientCARegistry) Verify(host string, certs []*x509.Certificate) bool {
	if r == nil {
		return false
	}
	pool, ok := r.pool(host)
	if !ok {
		return false
	}
	return verifyClientChain(pool, certs)
}

// verifyClientChain reports whether certs[0] chains to pool with the
// client-auth extended key usage and is valid now. certs[1:] are offered as
// intermediates. An empty chain (no certificate presented) is not valid.
func verifyClientChain(pool *x509.CertPool, certs []*x509.Certificate) bool {
	if pool == nil || len(certs) == 0 {
		return false
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{
		Roots:         pool,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	return err == nil
}

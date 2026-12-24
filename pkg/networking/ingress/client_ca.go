package ingress

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"sync"
	"time"
)

// serviceKey identifies the service that declared expose.clientCert and thus
// owns a client-CA pool.
type serviceKey struct {
	namespace string
	name      string
}

// caSet is a CA pool together with the certificates it was built from. x509
// cannot read a CertPool back or merge two, so we keep the parsed certs beside
// each pool: the handshake hint and the chain pre-filter both need them.
type caSet struct {
	pool  *x509.CertPool
	certs []*x509.Certificate
}

// ClientCARegistry holds inbound-mTLS client-CA pools keyed by the service that
// declared expose.clientCert. The ingress controller writes one pool per
// service (SetService); the TLS listener reads a per-host union at handshake
// time (ConfigFor) to decide whether to request a client certificate; and the
// request path verifies the presented certificate against the pool the route
// authorizes against (targetFor).
//
// Keying by service, not by host, keeps one service's clientCert from affecting
// another's even when they share a host: a route that names its own service
// demands that service's CA. The per-host union is used two ways: as the
// acceptable-CA hint at the handshake, and as the pool a *sibling* route (one
// without its own clientCert, on a host where some service has it) must present
// a certificate for — so enabling clientCert on one service never opens a plain
// route beside it. Concurrency-safe; reads are the hot path.
type ClientCARegistry struct {
	mu     sync.RWMutex
	pools  map[serviceKey]caSet // per-service verify pool + its certs
	hostOf map[serviceKey]string
	union  map[string]caSet // per-host union: handshake hint + sibling-route pool
}

// NewClientCARegistry returns an empty registry.
func NewClientCARegistry() *ClientCARegistry {
	return &ClientCARegistry{
		pools:  map[serviceKey]caSet{},
		hostOf: map[serviceKey]string{},
		union:  map[string]caSet{},
	}
}

// SetService installs or replaces the client-CA pool for the service
// namespace/name exposed on host. host is normalized to match handshake SNI
// lookups. An empty identity/host or no certs is ignored — use ForgetService
// to remove a service's pool.
func (r *ClientCARegistry) SetService(namespace, name, host string, certs []*x509.Certificate) {
	h := normalizeHost(host)
	if namespace == "" || name == "" || h == "" || len(certs) == 0 {
		return
	}
	key := serviceKey{namespace, name}
	r.mu.Lock()
	defer r.mu.Unlock()
	prevHost, had := r.hostOf[key]
	r.pools[key] = caSet{pool: poolFrom(certs), certs: certs}
	r.hostOf[key] = h
	if had && prevHost != h {
		r.rebuildUnionLocked(prevHost)
	}
	r.rebuildUnionLocked(h)
}

// ForgetService removes a service's client-CA pool. Its routes then have no
// pool, so the listener fails closed on them. Idempotent; nil-safe.
func (r *ClientCARegistry) ForgetService(namespace, name string) {
	if r == nil {
		return
	}
	key := serviceKey{namespace, name}
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.hostOf[key]
	delete(r.pools, key)
	delete(r.hostOf, key)
	if ok {
		r.rebuildUnionLocked(h)
	}
}

// rebuildUnionLocked recomputes host's union pool from the services currently
// exposed on it. The caller holds the write lock. A fresh CertPool pointer is
// produced on every change, which is what the per-connection cache keys on.
func (r *ClientCARegistry) rebuildUnionLocked(host string) {
	var all []*x509.Certificate
	for key, h := range r.hostOf {
		if h == host {
			all = append(all, r.pools[key].certs...)
		}
	}
	if len(all) == 0 {
		delete(r.union, host)
		return
	}
	r.union[host] = caSet{pool: poolFrom(all), certs: all}
}

// verifyTarget is what a route authorizes against, read atomically from the
// registry. pool is the exact CertPool pointer to verify against (and the key
// the per-connection cache uses, so a pool swap misses the cache); trusted are
// its CAs, used to pre-filter presented intermediates. required is whether a
// client certificate is needed at all; hasPool distinguishes "required but no
// pool is loaded" (fail closed, 503) from "pool present".
type verifyTarget struct {
	pool     *x509.CertPool
	trusted  []*x509.Certificate
	required bool
	hasPool  bool
}

// targetFor returns the verification target for a route, reading the pool
// pointer and its certs under one lock so they stay consistent. A route with
// its own clientCert authorizes against its service pool. A route without one,
// on a host where some service has clientCert, authorizes against that host's
// union — so a plain route never slips through beside a protected one. A route
// on a host with no clientCert anywhere needs no certificate. Nil-safe.
func (r *ClientCARegistry) targetFor(namespace, name, host string, routeRequiresClientCert, hostRequiresClientCert bool) verifyTarget {
	if r == nil {
		// No registry at all means no CA can ever be proven. A route that requires
		// a client cert must still fail closed (503), not fall through to serving
		// the origin unauthenticated.
		if routeRequiresClientCert || hostRequiresClientCert {
			return verifyTarget{required: true, hasPool: false}
		}
		return verifyTarget{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if routeRequiresClientCert {
		if s, ok := r.pools[serviceKey{namespace, name}]; ok {
			return verifyTarget{pool: s.pool, trusted: s.certs, required: true, hasPool: true}
		}
		return verifyTarget{required: true, hasPool: false}
	}
	h := normalizeHost(host)
	if u, ok := r.union[h]; ok {
		return verifyTarget{pool: u.pool, trusted: u.certs, required: true, hasPool: true}
	}
	// No union pool for this host. If the route says some service on it still
	// declares clientCert, the host is protected but its CA isn't loaded — require
	// a cert and report no pool (503), rather than serving this sibling route
	// unauthenticated.
	if hostRequiresClientCert {
		return verifyTarget{required: true, hasPool: false}
	}
	return verifyTarget{}
}

// HasServicePool reports whether a client-CA pool is registered for the
// service. Nil-safe.
func (r *ClientCARegistry) HasServicePool(namespace, name string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	_, ok := r.pools[serviceKey{namespace, name}]
	r.mu.RUnlock()
	return ok
}

// VerifyService reports whether certs authenticate against the service's own CA
// pool — the service-scoped check, so another service's CA on the same host
// never grants access. The request path uses targetFor (which also handles a
// sibling route's union and returns the pool pointer for per-connection
// caching); this is the simple service-only form for callers that need just a
// yes/no. Nil-safe.
func (r *ClientCARegistry) VerifyService(namespace, name string, certs []*x509.Certificate) bool {
	t := r.targetFor(namespace, name, "", true, false)
	if !t.hasPool {
		return false
	}
	ok, _ := verifyClientChain(t.pool, t.trusted, certs, newSigBudget())
	return ok
}

// maxCAHintBytes caps the acceptable-CA list offered in the handshake's
// CertificateRequest. The TLS message encodes the list as a 16-bit-length
// vector of distinguished names, so a host with enough CAs (or one with a very
// long name) would overflow it and break every handshake on that host. Past
// this budget we request a certificate but send no hint: the client still
// presents whatever cert it has (its selection does not depend on the hint),
// and the gate still verifies it against the real pool.
const maxCAHintBytes = 48 * 1024

// ConfigFor implements the per-SNI branch of tls.Config.GetConfigForClient.
// Client-cert handling is negotiated during the handshake — before the HTTP
// Host exists — so the only routing signal is SNI. When the SNI host has any
// clientCert route, return a clone of base that *requests* a client cert and
// offers that host's union of CAs as the acceptable-CA hint (omitted when it is
// too large to encode); otherwise return nil so the TLS stack keeps using base.
//
// The handshake only requests the certificate — it does not decide trust. Trust
// is decided per request against the pool the route authorizes against
// (targetFor), because one TLS connection (and its single SNI) can carry
// requests for several Hosts/routes. Session resumption is disabled on these
// hosts: a resumed session would carry the certificate (or none) from when it
// was first established, so a client that later presents a valid cert, or whose
// CA has rotated, must not be judged on a stale handshake. base must carry
// GetCertificate so the clone still serves the server cert.
func (r *ClientCARegistry) ConfigFor(hello *tls.ClientHelloInfo, base *tls.Config) *tls.Config {
	if r == nil || hello == nil || base == nil {
		return nil
	}
	r.mu.RLock()
	u, ok := r.union[normalizeHost(hello.ServerName)]
	r.mu.RUnlock()
	if !ok {
		return nil
	}
	c := base.Clone()
	c.ClientAuth = tls.RequestClientCert
	c.SessionTicketsDisabled = true
	if hint := hintPool(u.certs); hint != nil {
		c.ClientCAs = hint
	}
	return c
}

// hintPool returns a CertPool to offer as the handshake CA hint, or nil to send
// no hint when the encoded names would exceed maxCAHintBytes.
func hintPool(certs []*x509.Certificate) *x509.CertPool {
	total := 0
	for _, c := range certs {
		total += len(c.RawSubject) + 2 // +2 for the per-name length prefix
		if total > maxCAHintBytes || len(c.RawSubject) > maxCAHintBytes {
			return nil
		}
	}
	return poolFrom(certs)
}

// maxClientChainCerts bounds the certificates the gate will consider on a
// request. The handshake only *requests* a client cert (ConfigFor uses
// RequestClientCert) and does not pre-verify it, so the gate verifies whatever
// the client sent. A client can pad the Certificate message with decoys to
// force costly chain-building. 5 covers a leaf, two intermediates and the root
// with one to spare; a longer message is refused outright instead of verified.
const maxClientChainCerts = 5

// maxConstraintComparisons bounds the name-constraint checking x509.Verify will
// do. Pathological constraints (many excluded domains against a leaf with many
// SANs) can otherwise cost seconds. The pre-filter already drops untrusted
// intermediates before Verify, so only an operator's own CAs reach constraint
// checking. The product is reachable without abuse — a leaf with ~26 SANs under a
// CA permitting ~100 domains exceeds 2500, so Rune refuses a chain x509 would
// accept.
const maxConstraintComparisons = 2500

// maxConnSigChecks bounds the signature checks the chain pre-filter runs for one
// connection, summed across every client-cert verification on it — all its
// routes and HTTP/2 streams. signedByAny reaches a signature check only after the
// cheap issuer-name match, so a normal chain spends a handful. When the budget
// runs out the pre-filter stops accepting intermediates, the chain fails to
// build, and the request is refused (403); the gate also closes the connection
// ("Connection: close") so a fresh one starts with a fresh budget. Two legitimate
// clients can still reach the limit: one whose signing CA sits 33rd or later
// among trusted CAs of the same name — a fresh budget does not help, so its CA
// has to be ordered earlier — and a long-lived connection that accumulates 32
// checks across its routes and CA rotations, which the reconnect clears.
const maxConnSigChecks = 32

// sigBudget is a per-connection allowance of pre-filter signature checks. Callers
// without a connection pass a fresh one, so verification is always bounded.
type sigBudget struct{ remaining int }

func newSigBudget() *sigBudget { return &sigBudget{remaining: maxConnSigChecks} }

// spend consumes one signature check, returning false once the budget is gone.
// After that the pre-filter treats candidates as unsigned, which is fail-safe:
// fewer accepted intermediates can only make a chain fail to build, never pass.
func (b *sigBudget) spend() bool {
	if b == nil {
		return true
	}
	if b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

// verifyClientChain reports whether certs[0] chains to pool with the client-auth
// extended key usage and is valid now, and the earliest NotAfter across the
// verified chain (so a caching caller knows when the result must be recomputed).
// certs[1:] are candidate intermediates, but only those that chain by signature
// from a trusted CA (built downward from trusted) are passed to x509.Verify, and
// the pre-filter spends from budget per signature check: a visitor cannot make us
// verify a signature with a key it chose (e.g. a slow curve) before the chain is
// even trusted. The budget bounds only the pre-filter; x509.Verify applies its own
// internal cap on chain-building signature checks (100 per pool), and name-
// constraint comparisons are bounded separately by maxConstraintComparisons.
// An empty chain, or one longer than maxClientChainCerts, is not valid. budget may
// be nil, in which case a fresh per-call bound is used.
func verifyClientChain(pool *x509.CertPool, trusted, certs []*x509.Certificate, budget *sigBudget) (bool, time.Time) {
	if pool == nil || len(certs) == 0 || len(certs) > maxClientChainCerts {
		return false, time.Time{}
	}
	if budget == nil {
		budget = newSigBudget()
	}
	chains, err := certs[0].Verify(x509.VerifyOptions{
		Roots:                     pool,
		Intermediates:             trustedIntermediates(trusted, certs[1:], budget),
		KeyUsages:                 []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		MaxConstraintComparisions: maxConstraintComparisons,
	})
	if err != nil {
		return false, time.Time{}
	}
	return true, earliestNotAfter(chains[0])
}

// trustedIntermediates returns the candidates that chain by signature from a
// trusted CA (or an already-accepted candidate), built downward from trusted.
// A candidate signed by an untrusted key is dropped, so it never becomes a
// verifier in x509.Verify — the whole point of the pre-filter. The issuer name
// is matched before the signature is checked, so a large trusted set does not
// mean a crypto operation per CA.
func trustedIntermediates(trusted, candidates []*x509.Certificate, budget *sigBudget) *x509.CertPool {
	inter := x509.NewCertPool()
	accepted := append([]*x509.Certificate(nil), trusted...)
	remaining := append([]*x509.Certificate(nil), candidates...)
	for {
		added := false
		for i, c := range remaining {
			if c == nil || !signedByAny(c, accepted, budget) {
				continue
			}
			inter.AddCert(c)
			accepted = append(accepted, c)
			remaining[i] = nil
			added = true
		}
		if !added {
			return inter
		}
	}
}

// signedByAny reports whether c is validly signed by one of parents. The
// issuer-name match is cheap and gates the signature check, which is the costly
// part and the only thing spent from budget; once the budget is exhausted it
// reports false (fail-safe) rather than running another check.
func signedByAny(c *x509.Certificate, parents []*x509.Certificate, budget *sigBudget) bool {
	for _, p := range parents {
		if !bytes.Equal(c.RawIssuer, p.RawSubject) {
			continue
		}
		if !budget.spend() {
			return false
		}
		if c.CheckSignatureFrom(p) == nil {
			return true
		}
	}
	return false
}

// earliestNotAfter is the soonest expiry across a verified chain. The cached
// result must be recomputed once any certificate in the chain expires, not just
// the leaf.
func earliestNotAfter(chain []*x509.Certificate) time.Time {
	var earliest time.Time
	for _, c := range chain {
		if earliest.IsZero() || c.NotAfter.Before(earliest) {
			earliest = c.NotAfter
		}
	}
	return earliest
}

// poolFrom builds a CertPool from parsed certificates.
func poolFrom(certs []*x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	for _, c := range certs {
		p.AddCert(c)
	}
	return p
}

// ParseCACerts parses every CERTIFICATE block in pemBytes, skipping other
// block types and unparseable certs. It returns nil when none parse, so a
// caller can distinguish a usable CA bundle from one with no valid certificate.
func ParseCACerts(pemBytes []byte) []*x509.Certificate {
	var out []*x509.Certificate
	rest := pemBytes
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if c, err := x509.ParseCertificate(block.Bytes); err == nil {
			out = append(out, c)
		}
	}
	return out
}

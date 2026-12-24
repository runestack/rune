package ingress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runestack/rune/pkg/log"
)

// Config bundles the dependencies the ingress Subsystem needs.
type Config struct {
	// Router is the live host -> service table. Required.
	Router *Router

	// Challenges serves HTTP-01 ACME challenge tokens. Required.
	// Reads come on the HTTP listener; writes are made by the
	// ACME orchestrator.
	Challenges *MemChallengeStore

	// Certs is the TLS certificate loader. Required.
	Certs *CertLoader

	// ClientCAs holds per-service client-CA pools for inbound mTLS
	// (origin hardening). Optional; nil disables client-cert
	// verification entirely. When set, a host with a registered pool
	// requests a client cert at the handshake; the request path verifies
	// it against the route's pool.
	ClientCAs *ClientCARegistry

	// HTTPAddr is the bind address for the plain HTTP listener.
	// Default ":80". Use ":8080" or similar in dev mode to avoid
	// requiring CAP_NET_BIND_SERVICE.
	HTTPAddr string

	// HTTPSAddr is the bind address for the HTTPS listener.
	// Default ":443". Use ":8443" in dev mode. Empty disables TLS.
	HTTPSAddr string

	// UpstreamResolver maps (namespace, service, port) to a dial
	// target ("ip:port"). Returning an empty string means the
	// service is not currently reachable; the listener will return
	// 503. The data plane normally satisfies this via the local
	// VIP (RUNE-041); a stub returning vip:port is fine.
	UpstreamResolver UpstreamResolver

	// TakeConn is offered each connection before it is read, and returns
	// true if it has taken it over. The listeners receive connections to
	// every address of the node, including service VIPs, which aren't the
	// ingress's to answer.
	TakeConn func(net.Conn) bool

	// Logger is the structured logger. Defaults to "ingress".
	Logger log.Logger

	// ReadyTimeout caps how long Start blocks waiting for the
	// listeners to bind. Defaults to 5s.
	ReadyTimeout time.Duration
}

// UpstreamResolver returns the dial target for a service+port.
type UpstreamResolver interface {
	Resolve(namespace, service string, port int) (target string, ok bool)
}

// UpstreamDialer is implemented by an UpstreamResolver whose targets need its
// own dial.
type UpstreamDialer interface {
	DialUpstream(ctx context.Context, network, addr string) (net.Conn, error)
}

// FuncResolver lets callers pass a closure where an UpstreamResolver
// is required.
type FuncResolver func(namespace, service string, port int) (string, bool)

// Resolve calls f.
func (f FuncResolver) Resolve(ns, svc string, port int) (string, bool) { return f(ns, svc, port) }

func (c *Config) defaults() {
	if c.HTTPAddr == "" {
		c.HTTPAddr = ":80"
	}
	if c.Logger == nil {
		c.Logger = log.GetDefaultLogger().WithComponent("ingress")
	}
	if c.ReadyTimeout <= 0 {
		c.ReadyTimeout = 5 * time.Second
	}
}

// Subsystem implements the agent.Subsystem contract for the
// ingress controller. Lifecycle:
//
//   - Start binds both listeners and reports ready once both bind
//     successfully (or, if HTTPSAddr is empty, only HTTP).
//   - Stop closes the listeners and lets requests finish for half of
//     the time it is given.
type Subsystem struct {
	cfg Config

	mu       sync.Mutex
	httpSrv  *http.Server
	httpsSrv *http.Server
	httpLn   net.Listener
	httpsLn  net.Listener
	started  bool
	stopped  bool
	readyCh  chan struct{}
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	running  atomic.Int64 // requests being served, other than upgrades
	stopping atomic.Bool

	upstreams *http.Transport
	endDials  context.CancelFunc // cancels dials to instances, and refuses new ones
}

// Name returns the subsystem identifier used in logs and metrics.
func (s *Subsystem) Name() string { return "ingress" }

// Ready reports when both listeners are bound and serving.
func (s *Subsystem) Ready() <-chan struct{} { return s.readyCh }

// New constructs a Subsystem. Required Config fields are validated
// up front so misconfiguration fails fast at runed startup.
func New(cfg Config) (*Subsystem, error) {
	if cfg.Router == nil {
		return nil, errors.New("ingress: Router is required")
	}
	if cfg.Challenges == nil {
		return nil, errors.New("ingress: Challenges is required")
	}
	if cfg.Certs == nil {
		return nil, errors.New("ingress: Certs is required")
	}
	if cfg.UpstreamResolver == nil {
		return nil, errors.New("ingress: UpstreamResolver is required")
	}
	if cfg.TakeConn == nil {
		return nil, errors.New("ingress: TakeConn is required")
	}
	cfg.defaults()
	upstreams := http.DefaultTransport.(*http.Transport).Clone()
	upstreams.Proxy = nil // services are reached directly, whatever HTTP_PROXY says
	dials, endDials := context.WithCancel(context.Background())
	if d, ok := cfg.UpstreamResolver.(UpstreamDialer); ok {
		upstreams.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if err := dials.Err(); err != nil {
				return nil, err
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(dials, cancel)()
			// A dial is worth finishing only while its client waits.
			if scope, ok := ctx.Value(dialScopeKey{}).(dialScope); ok {
				ctx, cancel = context.WithDeadline(ctx, scope.by)
				defer cancel()
				defer context.AfterFunc(scope.req, cancel)()
			}
			return d.DialUpstream(ctx, network, addr)
		}
	}
	return &Subsystem{
		cfg:       cfg,
		readyCh:   make(chan struct{}),
		upstreams: upstreams,
		endDials:  endDials,
	}, nil
}

// Start binds both listeners and runs them in background goroutines.
// Returns the first bind error.
func (s *Subsystem) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("ingress: already started")
	}
	s.started = true
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.mu.Unlock()

	// HTTP listener.
	httpLn, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		cancel()
		return fmt.Errorf("ingress: bind http: %w", err)
	}
	httpLn = &untakenListener{Listener: httpLn, take: s.cfg.TakeConn}
	s.httpLn = httpLn
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.cfg.Logger.Warn("ingress http listener exited", log.Err(err))
		}
	}()
	s.cfg.Logger.Info("ingress http listening", log.Str("addr", httpLn.Addr().String()))

	// HTTPS listener (optional).
	if s.cfg.HTTPSAddr != "" {
		httpsLn, err := net.Listen("tcp", s.cfg.HTTPSAddr)
		if err != nil {
			_ = httpLn.Close()
			cancel()
			return fmt.Errorf("ingress: bind https: %w", err)
		}
		httpsLn = &untakenListener{Listener: httpsLn, take: s.cfg.TakeConn}
		s.httpsLn = httpsLn
		tlsCfg := &tls.Config{
			GetCertificate: s.cfg.Certs.GetCertificate,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"h2", "http/1.1"},
		}
		// Per-SNI inbound mTLS (origin hardening). Whether to request a
		// client cert is negotiated during the handshake, before the
		// HTTP Host is known, so we vary the config by SNI: hosts with a
		// registered client-CA pool request a client cert; all others
		// fall through to the base config (no client auth). Trust is
		// decided per request, not here.
		if s.cfg.ClientCAs != nil {
			base := tlsCfg.Clone()
			tlsCfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				return s.cfg.ClientCAs.ConfigFor(hello, base), nil
			}
		}
		s.httpsSrv = &http.Server{
			Handler:           http.HandlerFunc(s.serveHTTPS),
			TLSConfig:         tlsCfg,
			ReadHeaderTimeout: 10 * time.Second,
			// Give each connection a client-cert verification cache, shared by
			// its requests (keep-alive and HTTP/2 streams), so the gate verifies
			// once per connection instead of per request.
			ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
				return context.WithValue(ctx, connVerifyCtxKey{}, newConnVerify())
			},
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			tlsLn := tls.NewListener(httpsLn, tlsCfg)
			if err := s.httpsSrv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.cfg.Logger.Warn("ingress https listener exited", log.Err(err))
			}
		}()
		s.cfg.Logger.Info("ingress https listening", log.Str("addr", httpsLn.Addr().String()))
	}

	// Use the supplied ctx for cancellation propagation: when ctx
	// fires, trigger the runCtx so future shutdown sequencing is
	// coupled to caller intent.
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		select {
		case <-ctx.Done():
			cancel()
		case <-runCtx.Done():
		}
	}()

	close(s.readyCh)
	return nil
}

// untakenListener is a listener without the connections take takes over.
type untakenListener struct {
	net.Listener
	take func(net.Conn) bool
}

func (l *untakenListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil || !l.take(conn) {
			return conn, err
		}
	}
}

// maxDrain bounds how long Stop lets requests finish.
const maxDrain = 30 * time.Second

// drainPoll is how often Stop looks whether any request is still running.
const drainPoll = 50 * time.Millisecond

// Stop closes the listeners and lets requests finish for half of what is left
// of ctx, at most maxDrain. The dataplane stops next and carries these
// requests' connections to their instances, so it keeps the other half, or
// all that is left once no request is running. Requests still running at the
// limit are left running, and the dataplane's stop rules apply to those whose
// connections it carries: one whose answer began and then paused is cut as
// soon as the dataplane stops, the rest when its time is up. The others end
// with runed. Connections without a request, and upgraded ones, aren't waited
// for.
func (s *Subsystem) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	cancel := s.cancel
	s.mu.Unlock()

	limit := maxDrain
	if d, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(d)/2)
	}
	start := time.Now()
	drainCtx, drainCancel := context.WithTimeout(ctx, limit)
	defer drainCancel()
	// Shutdown also waits for connections that carry no request: a new one
	// for its first seconds, an HTTP/2 one until it closes. Those would only
	// take time from the dataplane.
	go func() {
		tick := time.NewTicker(drainPoll)
		defer tick.Stop()
		for {
			select {
			case <-drainCtx.Done():
				return
			case <-tick.C:
				if s.running.Load() == 0 {
					drainCancel()
					return
				}
			}
		}
	}()
	// Both at once, so that neither keeps accepting while the other drains.
	var drained sync.WaitGroup
	for _, srv := range []*http.Server{s.httpSrv, s.httpsSrv} {
		if srv != nil {
			drained.Go(func() { _ = srv.Shutdown(drainCtx) })
		}
	}
	drained.Wait()
	// Past its share of the stop the ingress connects to no instance, not even
	// for a request's second try, so that nothing it starts outlasts it.
	// Requests already connected are left running.
	s.endDials()
	s.stopping.Store(true)
	if n := s.running.Load(); n > 0 {
		s.cfg.Logger.Warn("ingress stopped with requests still running",
			log.Int("requests", int(n)), log.Duration("waited", time.Since(start)))
	}
	// The dataplane counts connections kept for reuse as open, and would wait
	// for them when it stops.
	s.upstreams.CloseIdleConnections()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return nil
}

// serveHTTP handles port-80 requests. Two cases:
//   - /.well-known/acme-challenge/<token> — serve from challenge store.
//   - everything else — proxy to the upstream resolved from Host.
func (s *Subsystem) serveHTTP(w http.ResponseWriter, r *http.Request) {
	r, done := s.track(r)
	defer done()
	if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		token := strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")
		if v, ok := s.cfg.Challenges.Get(token); ok {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, v)
			return
		}
		http.NotFound(w, r)
		return
	}
	s.proxy(w, r, "http")
}

// serveHTTPS handles port-443 requests. Always proxy.
func (s *Subsystem) serveHTTPS(w http.ResponseWriter, r *http.Request) {
	r, done := s.track(r)
	defer done()
	s.proxy(w, r, "https")
}

// track counts a request while it is served, and gives the request a way to
// stop being counted: an upgrade calls it once switched, since the server no
// longer waits for it.
func (s *Subsystem) track(r *http.Request) (*http.Request, func()) {
	s.running.Add(1)
	var once sync.Once
	done := func() { once.Do(func() { s.running.Add(-1) }) }
	return r.WithContext(context.WithValue(r.Context(), trackedKey{}, done)), done
}

type trackedKey struct{}

// untrack stops counting the request ctx belongs to.
func untrack(ctx context.Context) {
	if done, ok := ctx.Value(trackedKey{}).(func()); ok {
		done()
	}
}

// peerIP extracts the IP from an http.Request.RemoteAddr ("ip:port", set
// by the server from the connection — not spoofable via headers). Returns
// nil when it can't be parsed, which PeerAllowed treats as deny under an
// active allowlist.
func peerIP(remoteAddr string) net.IP {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr // already a bare IP?
	}
	return net.ParseIP(host)
}

// mtlsGate decides whether a request may proceed under inbound mTLS
// (expose.clientCert). It fails CLOSED. A route authorizes against the pool in
// target: its own service's pool, or — for a plain route on a host where some
// service has clientCert — that host's union, so enabling clientCert never
// opens a plain route beside it. The handshake only requests a client cert,
// keyed by SNI (see ClientCARegistry.ConfigFor), which need not equal the
// request Host, so authorization is decided here.
//
//   - no certificate required for this route/host -> proceed
//   - plaintext (:80): no handshake, so no client cert -> 403
//   - required but no CA pool loaded -> 503
//   - certificate does not verify: 421 if the SNI did not match the Host (wrong
//     connection; an HTTP/2 client may retry on the right one), else 403
//
// verify runs before the SNI check: a client that presents a valid certificate
// is served whatever SNI it used (e.g. a proxy with a fixed SNI fronting several
// Hosts), and the retryable 421 is reserved for the case where no valid cert was
// presented and the SNI was wrong. Returns (status, false) to reject, or
// (0, true) to proceed.
func mtlsGate(scheme string, target verifyTarget, sniMatchesHost bool, verify func() bool) (int, bool) {
	if !target.required {
		return 0, true
	}
	if scheme != "https" {
		return http.StatusForbidden, false
	}
	if !target.hasPool {
		return http.StatusServiceUnavailable, false
	}
	if !verify() {
		if !sniMatchesHost {
			return http.StatusMisdirectedRequest, false
		}
		return http.StatusForbidden, false
	}
	return 0, true
}

// clientChain returns the certificates the client presented. The handshake only
// requests a cert (ConfigFor uses RequestClientCert), so the TLS stack neither
// builds nor verifies a chain — the gate verifies these against the route's
// pool. verifyClientChain caps the count before any work and the pre-filter
// spends from a per-connection budget, so the cost of a long or padded message
// is bounded.
func clientChain(cs *tls.ConnectionState) []*x509.Certificate {
	if cs == nil {
		return nil
	}
	return cs.PeerCertificates
}

// clientCertRefusalReason turns a gate status into a plain sentence for the
// refusal log, so an operator sees why a request was turned away rather than
// having to reconstruct it from the boolean fields.
func clientCertRefusalReason(code int, scheme string, nCerts int, budgetSpent bool) string {
	switch {
	case code == http.StatusServiceUnavailable:
		return "no client-CA pool loaded for a host that requires a client certificate"
	case code == http.StatusMisdirectedRequest:
		return "connection was not asked for a certificate valid for this host (SNI selects a different host's pool)"
	case scheme != "https":
		return "plaintext request to a host that requires a client certificate"
	case nCerts == 0:
		return "no client certificate presented"
	case nCerts > maxClientChainCerts:
		return "client certificate chain exceeds the limit"
	case budgetSpent:
		// The budget is gone, so the chain pre-filter may have stopped before it
		// could accept this client's signing CA. "Not trusted" and "limit reached"
		// are indistinguishable here, so name both — the limit is the part an
		// operator can act on.
		return "client certificate not trusted for this host, or the per-connection signature-check limit was reached before it could be verified"
	default:
		return "client certificate not trusted for this host"
	}
}

func (s *Subsystem) proxy(w http.ResponseWriter, r *http.Request, scheme string) {
	rt, ok := s.cfg.Router.Match(r.Host, r.URL.Path)
	if !ok {
		http.Error(w, "no route for host "+r.Host, http.StatusNotFound)
		return
	}
	// Source-IP allowlist (origin hardening). Checked against the real TCP
	// peer (r.RemoteAddr), never a forwarding header which the client can
	// set. Empty allowlist = allow all.
	if !rt.PeerAllowed(peerIP(r.RemoteAddr)) {
		s.cfg.Logger.Warn("ingress: source not in allowCidrs; rejecting",
			log.Str("host", r.Host),
			log.Str("peer", r.RemoteAddr))
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// Inbound mTLS (origin hardening). Fail closed and authorize each request
	// against the pool the route owns. The handshake only requests a client cert,
	// keyed by SNI, which the client picks independently of the request Host; so
	// the request Host — not the SNI — selects the pool a request is checked
	// against, and a route with no pool of its own on a clientCert host is still
	// required to present a trusted cert (or is refused).
	target := s.cfg.ClientCAs.targetFor(rt.Namespace, rt.Service, rt.Host, rt.RequireClientCert, rt.HostRequiresClientCert)
	sniMatchesHost := r.TLS != nil && normalizeHost(r.TLS.ServerName) == rt.Host
	// Verification is cached per connection on the pool pointer, so one
	// connection verifies a given pool at most once, shared across its HTTP/2
	// streams; a pool swap is a new pointer and misses the cache.
	cv := connVerifyFrom(r.Context())
	verify := func() bool {
		if r.TLS == nil {
			return false
		}
		chain := clientChain(r.TLS)
		var budget *sigBudget
		if cv != nil {
			budget = cv.budget // shared per-connection allowance, spent under cv's lock
		}
		do := func() (bool, time.Time) { return verifyClientChain(target.pool, target.trusted, chain, budget) }
		if cv == nil {
			ok, _ := do()
			return ok
		}
		return cv.verify(target.pool, do)
	}
	nCerts := 0
	if r.TLS != nil {
		nCerts = len(r.TLS.PeerCertificates)
	}
	if code, allow := mtlsGate(scheme, target, sniMatchesHost, verify); !allow {
		budgetSpent := cv != nil && cv.budgetSpent()
		s.cfg.Logger.Warn("ingress: clientCert check failed; rejecting",
			log.Str("host", r.Host),
			log.Str("scheme", scheme),
			log.Str("reason", clientCertRefusalReason(code, scheme, nCerts, budgetSpent)),
			log.Bool("caLoaded", target.hasPool),
			log.Int("certsPresented", nCerts),
			log.Int("certLimit", maxClientChainCerts),
			log.Int("sigCheckLimit", maxConnSigChecks),
			log.Bool("sigBudgetSpent", budgetSpent),
			log.Bool("sniMatch", sniMatchesHost),
			log.Int("status", code))
		// Ask the server to close the connection after this response when the
		// client can't satisfy the Host on it: a 403 (never asked for a cert, or
		// presented an invalid one) always, and a 421 (wrong SNI) only when the
		// shared signature-check budget is spent — a 421 connection is otherwise
		// fine for its own SNI host. Go's HTTP/1 and HTTP/2 servers both honour
		// this header (HTTP/2 with a graceful GOAWAY), so the response is still
		// delivered and other in-flight streams on the connection finish. Closing
		// the net.Conn directly instead would truncate this response and cut those
		// sibling streams.
		if code == http.StatusForbidden || (code == http.StatusMisdirectedRequest && budgetSpent) {
			w.Header().Set("Connection", "close")
		}
		http.Error(w, "forbidden", code)
		return
	}
	upstreamTarget, ok := s.cfg.UpstreamResolver.Resolve(rt.Namespace, rt.Service, rt.Port)
	if !ok || upstreamTarget == "" {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	upstream := &url.URL{
		Scheme: "http",
		Host:   upstreamTarget,
	}
	rp := httputil.NewSingleHostReverseProxy(upstream)
	retry := retryOnce{next: s.upstreams}
	if o, ok := s.cfg.UpstreamResolver.(UpstreamRetrier); ok {
		retry.other = o.ResolveOther
		retry.rescued = func(failed, other string) {
			s.cfg.Logger.Debug("instance unreachable, request sent to another",
				log.Str("host", r.Host), log.Str("failed", failed), log.Str("other", other))
		}
	}
	rp.Transport = retry
	rp.ErrorLog = nil
	rp.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == http.StatusSwitchingProtocols {
			untrack(resp.Request.Context())
		}
		return nil
	}
	rp.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
		logf := s.cfg.Logger.Warn
		if s.stopping.Load() {
			logf = s.cfg.Logger.Debug // Stop logs those it left running, once
		}
		logf("ingress proxy error",
			log.Str("host", req.Host),
			log.Str("path", req.URL.Path),
			log.Err(err))
		http.Error(rw, "bad gateway: "+err.Error(), http.StatusBadGateway)
	}
	// Preserve the original Host header.
	origHost := r.Host
	director := rp.Director
	rp.Director = func(req *http.Request) {
		director(req)
		req.Host = origHost
		req.Header.Set("X-Forwarded-Host", origHost)
		req.Header.Set("X-Forwarded-Proto", scheme)
	}
	rp.ServeHTTP(w, r)
}

// HTTPAddr returns the bound HTTP listener address. Useful for
// tests using port :0.
func (s *Subsystem) HTTPAddr() string {
	if s.httpLn == nil {
		return ""
	}
	return s.httpLn.Addr().String()
}

// HTTPSAddr returns the bound HTTPS listener address.
func (s *Subsystem) HTTPSAddr() string {
	if s.httpsLn == nil {
		return ""
	}
	return s.httpsLn.Addr().String()
}

// JoinHostPort is a tiny convenience for callers building dial
// targets without importing net.
func JoinHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

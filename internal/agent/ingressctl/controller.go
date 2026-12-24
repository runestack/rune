// Package ingressctl reconciles the ingress route table from the
// service store and resolves upstream targets from the dataplane
// endpoint cache.
//
// This is the consumer side of the RUNE-066 wiring whose producer
// half lives in pkg/orchestrator/instance (instance_endpoints.go)
// (PublishService -> OrderedLog -> dataplane.Cache). Without this
// controller, the ingress Subsystem's Router stays empty and every
// inbound request to an `expose.host` returns 404.
package ingressctl

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runestack/rune/internal/agent/dataplane"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// secretGetter is the subset of *repos.SecretRepo the controller reads secrets
// through. An interface so a test can inject a store that fails, to prove a
// transient read error keeps the existing clientCert pool rather than
// withdrawing it (which would take a protected site down on a store hiccup).
type secretGetter interface {
	Get(ctx context.Context, namespace, name string) (*types.Secret, error)
}

// routeApplier is the one method the controller uses on the ingress route
// table: replace the whole table each reconcile. *ingress.Router satisfies it.
type routeApplier interface {
	Apply([]ingress.Route)
}

// Config bundles the controller's required dependencies.
type Config struct {
	// Router is the ingress route table to keep in sync. Required. It is the
	// narrow applier interface (satisfied by *ingress.Router) rather than the
	// concrete type, so a test can observe the route swap against the
	// clientCert-host publish and pin their order.
	Router routeApplier
	// Store is the agent's local state store. Required.
	Store store.Store
	// Cache is the dataplane endpoint cache used by Resolve to
	// answer ingress.UpstreamResolver lookups. Required.
	Cache *dataplane.Cache
	// NodeID is this node, for services that prefer or require a local
	// instance.
	NodeID string
	// Targets chooses an instance for each request to a service that has an
	// address. Without it, the ingress dials the address.
	Targets ingressTargets
	// ACME is the optional certificate orchestrator. When non-nil,
	// the controller submits a Request for every service whose
	// Expose.TLS asks for ACME on each reconcile.
	ACME *acme.Orchestrator
	// Secrets, when set, lets the controller resolve `tls.mode:
	// manual` exposes by reading the named Secret and pushing its
	// `tls.crt` / `tls.key` data into Certs on each reconcile (so
	// secret rotation flows through without operator action).
	Secrets secretGetter
	// Certs is the same CertStore the ACME orchestrator + ingress
	// cert loader are wired against. Required to enable manual
	// mode; nil disables manual-mode handling.
	Certs acme.CertStore
	// ClientCAs is the per-service client-CA registry shared with the
	// ingress listener for inbound mTLS. When set (and Secrets is
	// available), the controller resolves each exposed service's
	// clientCert.caSecret into that service's pool and pushes it here. nil
	// disables clientCert handling.
	ClientCAs *ingress.ClientCARegistry
	// Logger is the structured logger. Defaults to "ingressctl".
	Logger log.Logger
	// ReconcilePeriod is how often the controller rebuilds the
	// route table from the store as a safety net. Defaults to 2s.
	ReconcilePeriod time.Duration
	// ReservedHostPorts are host ports owned by the edge ingress
	// listener (typically 80/443). Resolve dials containers directly for
	// services on them, instead of the service VIP.
	ReservedHostPorts []int
}

// Controller reconciles ingress routes from the service store and
// implements ingress.UpstreamResolver against the dataplane cache.
type Controller struct {
	cfg Config

	mu        sync.RWMutex
	lastHosts map[string]struct{} // for log noise control

	// svcSnapshot is the service set from the most recent reconcile,
	// keyed by "<namespace>/<name>". Resolve runs on every inbound
	// ingress request, so it reads this in-memory snapshot rather than
	// hitting the store per request. Rebuilt every ReconcilePeriod.
	svcSnapshot map[string]*types.Service

	// manualPairs holds, per host and source secret, the secret last
	// handled, so a pass does PEM work and writes only when it changes.
	// Keying by source keeps services that share a host from overwriting
	// each other's cert every pass.
	manualPairs map[string]map[string]manualPair

	// clientCAApplied records what was last pushed to the ClientCAs registry,
	// keyed by "<namespace>/<name>" of the owning service. A pass re-parses and
	// re-pushes only when something changes. The hash is of the ca.crt content,
	// not the secret version, because a rollback can recreate a secret at
	// version 1 with different content (releasectl Revert -> Create). The host
	// is tracked so moving a service to a new host re-pushes (the registry keys
	// pools by host, so the old host must be rebuilt). The ref is tracked so a
	// caSecret repointed to a now-unreadable secret withdraws rather than keeps
	// the old CA. Entries are dropped when a service stops declaring clientCert
	// or its CA is withdrawn.
	clientCAApplied map[string]caApplied

	// manualLogged dedups warning logs on manual-TLS failures so a
	// single bad secret doesn't spam the journal at the 2 s reconcile
	// cadence. Keyed by "<host>::<errKind>"; first failure logs, then
	// suppressed until ManualLogRepeat has elapsed (or the next
	// successful push clears the entry).
	manualLogged map[string]time.Time

	// sharedHostWarned remembers hosts we have already warned about carrying both
	// a clientCert route and a plain route, so the warning (that enabling
	// clientCert now makes the plain siblings require a cert too) logs once on the
	// transition, not every reconcile. Dropped when the host stops being shared.
	sharedHostWarned map[string]struct{}
}

// manualPair identifies a source secret's contents. createdAt tells a
// secret deleted and created again from the one before it, since its version
// starts over. err is why its cert and key were refused, or nil.
type manualPair struct {
	version   int
	createdAt int64
	err       error
}

// caApplied is what applyClientCert last pushed for a service: the ca.crt
// content hash, the host it was pushed under, and the caSecret ref it came
// from.
type caApplied struct {
	hash [32]byte
	host string
	ref  string
}

// ManualLogRepeat is how often we re-emit "still failing" warnings
// for a misconfigured manual-TLS Secret. First failure logs
// immediately; subsequent failures of the same (host, errKind) are
// suppressed until this interval elapses. A successful push clears
// the dedup entry so the next failure logs immediately again.
const ManualLogRepeat = 5 * time.Minute

// New constructs a Controller. Logger and ReconcilePeriod default.
func New(cfg Config) *Controller {
	if cfg.Logger == nil {
		cfg.Logger = log.GetDefaultLogger().WithComponent("ingressctl")
	}
	if cfg.ReconcilePeriod <= 0 {
		cfg.ReconcilePeriod = 2 * time.Second
	}
	return &Controller{
		cfg:              cfg,
		lastHosts:        map[string]struct{}{},
		manualPairs:      map[string]map[string]manualPair{},
		manualLogged:     map[string]time.Time{},
		svcSnapshot:      map[string]*types.Service{},
		clientCAApplied:  map[string]caApplied{},
		sharedHostWarned: map[string]struct{}{},
	}
}

// ingressTargets is the dataplane's choice of an instance for one request, and
// the connection to it.
type ingressTargets interface {
	IngressTarget(serviceID string, port int, checkPolicy bool) (string, bool)
	IngressTargetOther(failed string) (string, bool)
	DialIngress(ctx context.Context, addr string) (net.Conn, error)
}

// DialUpstream implements ingress.UpstreamDialer, for the addresses Resolve
// returns.
func (c *Controller) DialUpstream(ctx context.Context, _, addr string) (net.Conn, error) {
	var conn net.Conn
	var err error
	if c.cfg.Targets != nil {
		conn, err = c.cfg.Targets.DialIngress(ctx, addr)
	} else {
		conn, err = (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", addr)
	}
	// A dial cut short by its time limit failed; one cancelled because the
	// request ended, or the ingress stopped, did not.
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		err = fmt.Errorf("%w: %w", ingress.ErrUpstreamUnreachable, err)
	}
	return conn, err
}

// ResolveOther implements ingress.UpstreamRetrier: it names another instance
// than the one in failed, an address from Resolve.
func (c *Controller) ResolveOther(failed string) (string, bool) {
	if c.cfg.Targets == nil {
		return "", false
	}
	return c.cfg.Targets.IngressTargetOther(failed)
}

// Resolve implements ingress.UpstreamResolver. For a service with an address,
// the dataplane chooses an instance for each request, as the address would for
// a connection. Until the service has an address, a healthy cached endpoint is
// chosen.
//
// port is the service's port. If the ingress owns it or the targetPort, the
// service's network policy is skipped: those services always bypassed it, and
// a policy can't name the ingress, so applying it could cut off one that works.
func (c *Controller) Resolve(namespace, service string, port int) (string, bool) {
	if service == "" || port == 0 {
		return "", false
	}
	svc, ok := c.lookupService(namespace, service)
	if !ok {
		return "", false
	}
	p := types.ServicePort{Port: port}
	if declared := tcpPort(svc, port); declared != nil {
		p = *declared
	}
	direct := dataplane.PortReserved(c.cfg.ReservedHostPorts, port) ||
		dataplane.PortReserved(c.cfg.ReservedHostPorts, p.TargetPort)
	if vip := serviceVIP(svc); vip != "" {
		if c.cfg.Targets == nil {
			if direct {
				return c.pick(svc, p)
			}
			return net.JoinHostPort(vip, strconv.Itoa(port)), true
		}
		if target, ok := c.cfg.Targets.IngressTarget(svc.ID, port, !direct); ok || !direct {
			return target, ok
		}
		// The ingress's own ports skip the policy, so a listener that isn't
		// open yet is no reason to refuse.
	}
	return c.pick(svc, p)
}

// pick chooses a healthy cached endpoint of svc for port p.
func (c *Controller) pick(svc *types.Service, p types.ServicePort) (string, bool) {
	if c.cfg.Cache == nil || svc.ID == "" {
		return "", false
	}
	pref := ""
	if svc.Discovery != nil {
		pref = svc.Discovery.LocalityPreference
	}
	ep, ok := c.cfg.Cache.Pick(svc.ID, pref, c.cfg.NodeID)
	if !ok || ep.IP == "" {
		return "", false
	}
	return net.JoinHostPort(ep.IP, strconv.Itoa(ep.TargetPortFor(p))), true
}

// lookupService resolves a service by namespace+name. It serves the
// in-memory snapshot built by the reconcile loop so Resolve stays off
// the store on the request hot path; before the first reconcile (or
// for a service not yet snapshotted) it falls back to a single
// time-bounded store Get.
func (c *Controller) lookupService(namespace, name string) (*types.Service, bool) {
	if name == "" {
		return nil, false
	}
	c.mu.RLock()
	svc, ok := c.svcSnapshot[namespace+"/"+name]
	c.mu.RUnlock()
	if ok {
		return svc, true
	}
	if c.cfg.Store == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var fresh types.Service
	if err := c.cfg.Store.Get(ctx, types.ResourceTypeService, namespace, name, &fresh); err != nil {
		return nil, false
	}
	return &fresh, true
}

func serviceVIP(svc *types.Service) string {
	if svc == nil || svc.Discovery == nil {
		return ""
	}
	return svc.Discovery.VIP
}

// Run blocks until ctx is done, periodically rebuilding the route
// table from the service store. Safe to call once per Controller.
func (c *Controller) Run(ctx context.Context) {
	c.reconcile(ctx)
	t := time.NewTicker(c.cfg.ReconcilePeriod)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.reconcile(ctx)
		}
	}
}

func (c *Controller) reconcile(ctx context.Context) {
	var svcs []types.Service
	if err := c.cfg.Store.ListAll(ctx, types.ResourceTypeService, &svcs); err != nil {
		c.cfg.Logger.Warn("reconcile: list services failed", log.Err(err))
		return
	}
	// Refresh the service snapshot Resolve reads on the request path.
	snapshot := make(map[string]*types.Service, len(svcs))
	for i := range svcs {
		s := &svcs[i]
		snapshot[s.Namespace+"/"+s.Name] = s
	}
	c.mu.Lock()
	c.svcSnapshot = snapshot
	c.mu.Unlock()

	routes := make([]ingress.Route, 0)
	hosts := make(map[string]struct{})
	clientCADeclared := make(map[string]struct{})
	clientCertHosts := make(map[string]struct{})
	plainHosts := make(map[string]struct{})
	c.pruneManualPairs(svcs)
	for i := range svcs {
		s := &svcs[i]
		if s.Expose == nil || s.Expose.Host == "" {
			continue
		}
		port := exposedPort(s)
		if port == 0 {
			continue
		}
		allowCIDRs := parseAllowCIDRs(s.Expose.AllowCIDRs, s.Expose.Host, c.cfg.Logger)
		routes = append(routes, ingress.Route{
			Host:       s.Expose.Host,
			Namespace:  s.Namespace,
			Service:    s.Name,
			Port:       port,
			Path:       s.Expose.Path,
			AllowCIDRs: allowCIDRs,
			// A configured allowlist whose entries all failed to parse must deny,
			// not fall through to allow-all. Cast validates allowCidrs, but an
			// older record or another write path could store an invalid entry.
			DenyAll:           len(s.Expose.AllowCIDRs) > 0 && len(allowCIDRs) == 0,
			RequireClientCert: s.Expose.ClientCert != nil && s.Expose.ClientCert.CASecret != "",
		})
		hosts[s.Expose.Host] = struct{}{}
		if c.cfg.ACME != nil && s.Expose.TLS.IsACME() {
			c.cfg.ACME.Submit(acme.Request{
				Namespace: s.Namespace,
				Name:      s.Name,
				Host:      s.Expose.Host,
			})
		} else if usesManualTLS(s) {
			c.applyManualTLS(ctx, s)
		}
		// Normalized exactly as the router and the gate do (lowercase, no port, no
		// leading dot), so the shared-host check sees two spellings of one host as
		// the same host. The per-route clientCert requirement is stamped by
		// Router.Apply, which normalizes identically.
		host := ingress.NormalizeHost(s.Expose.Host)
		if s.Expose.ClientCert != nil && s.Expose.ClientCert.CASecret != "" {
			clientCADeclared[s.Namespace+"/"+s.Name] = struct{}{}
			clientCertHosts[host] = struct{}{}
			c.applyClientCert(ctx, s)
		} else {
			plainHosts[host] = struct{}{}
		}
	}
	c.cfg.Router.Apply(routes)
	c.pruneClientCAs(clientCADeclared)
	c.warnSharedClientCertHosts(clientCertHosts, plainHosts)

	// Log only when the host set changes so steady-state reconciles
	// stay quiet.
	c.mu.Lock()
	changed := !sameSet(c.lastHosts, hosts)
	c.lastHosts = hosts
	c.mu.Unlock()
	if changed {
		c.cfg.Logger.Info("ingress routes applied",
			log.Int("count", len(routes)),
			log.Any("hosts", keys(hosts)))
	}
}

// applyManualTLS loads the Secret referenced by Expose.TLS.Secret and
// pushes its tls.crt / tls.key into the cert store. A secret already handled
// for the host is skipped until it changes, so the steady state does no PEM
// work or writes every 2 s.
//
// Expose.TLS.Secret accepts the three canonical resource-ref shapes
// (see types.ParseResourceRefWithDefaults): bare name, ns/name
// shorthand, FQDN secret ref. Non-secret types are rejected.
//
// Quiet on missing wiring (Secrets / Certs nil): the ingress route
// is still applied so HTTP works; TLS handshakes will surface "no
// cert for host" until the operator notices the missing secret. The
// API-server validator is responsible for catching obvious cast-time
// shapes (mode: manual + empty Secret).
func (c *Controller) applyManualTLS(ctx context.Context, s *types.Service) {
	if c.cfg.Secrets == nil || c.cfg.Certs == nil {
		return
	}
	host := s.Expose.Host

	ref, refErr := types.ParseResourceRefWithDefaults(s.Expose.TLS.Secret, types.ResourceTypeSecret, s.Namespace)
	if refErr != nil {
		c.warnManualOnce(host, "ref-parse", "manual TLS: secret ref parse failed",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", s.Expose.TLS.Secret),
			log.Err(refErr))
		return
	}
	if ref.Type != types.ResourceTypeSecret {
		c.warnManualOnce(host, "ref-not-secret", "manual TLS: ref is not a secret",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", s.Expose.TLS.Secret),
			log.Str("refType", string(ref.Type)))
		return
	}
	source := ref.Namespace + "/" + ref.Name
	secret, err := c.cfg.Secrets.Get(ctx, ref.Namespace, ref.Name)
	if err != nil {
		c.warnManualOnce(host, "secret-lookup", "manual TLS: secret lookup failed",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", ref.Namespace+"/"+ref.Name),
			log.Err(err))
		return
	}
	cert := secret.Data["tls.crt"]
	key := secret.Data["tls.key"]
	if cert == "" || key == "" {
		c.warnManualOnce(host, "missing-keys", "manual TLS: secret missing tls.crt/tls.key data keys",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", ref.Namespace+"/"+ref.Name))
		return
	}

	pair := manualPair{version: secret.Version, createdAt: secret.CreatedAt.UnixNano()}
	c.mu.RLock()
	prev, known := c.manualPairs[host][source]
	c.mu.RUnlock()
	known = known && prev.version == pair.version && prev.createdAt == pair.createdAt
	if known && prev.err == nil {
		return
	}
	if known {
		pair = prev
	} else {
		// Set stores before it loads, so a pair that does not load must not
		// reach it: it would replace the cert being served.
		_, pair.err = tls.X509KeyPair([]byte(cert), []byte(key))
		c.mu.Lock()
		if c.manualPairs[host] == nil {
			c.manualPairs[host] = map[string]manualPair{}
		}
		c.manualPairs[host][source] = pair
		delete(c.manualLogged, host+"::bad-pair:"+source) // report each bad version at once
		c.mu.Unlock()
	}
	if pair.err != nil {
		c.warnManualOnce(host, "bad-pair:"+source,
			"manual TLS: secret's tls.crt and tls.key do not load as a pair; not stored, the host keeps any cert it had",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", source),
			log.Int("secretVersion", secret.Version),
			log.Err(pair.err))
		return
	}

	if err := c.cfg.Certs.Set(ctx, host, []byte(cert), []byte(key)); err != nil {
		c.warnManualOnce(host, "cert-set", "manual TLS: cert store Set failed",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", ref.Namespace+"/"+ref.Name),
			log.Err(err))
		// Forget the version so the next tick retries, but not that the host
		// uses this secret: its earlier cert may be the one stored, which
		// pruneManualPairs must know if the service goes away.
		c.mu.Lock()
		c.manualPairs[host][source] = manualPair{}
		c.mu.Unlock()
		return
	}
	// On success: clear any prior warn-dedup entries for this host so
	// the next failure (if there is one) logs immediately again, and
	// emit the success line (which is always logged — it's rare).
	c.clearManualWarns(host)
	c.cfg.Logger.Info("manual TLS: cert loaded from secret",
		log.Str("host", host),
		log.Str("namespace", s.Namespace),
		log.Str("secret", ref.Namespace+"/"+ref.Name),
		log.Int("secretVersion", secret.Version))
}

// usesManualTLS reports whether s serves a cert from a secret it names.
func usesManualTLS(s *types.Service) bool {
	return s.Expose != nil && s.Expose.TLS != nil &&
		s.Expose.TLS.Mode == types.ExposeTLSModeManual && s.Expose.TLS.Secret != ""
}

// pruneManualPairs forgets every secret of a host that stopped using one of
// them. A secret the host returns to is then stored again, as is one whose
// cert the dropped secret had replaced.
func (c *Controller) pruneManualPairs(svcs []types.Service) {
	type use struct{ host, source string }
	used := make(map[use]struct{})
	for i := range svcs {
		s := &svcs[i]
		if !usesManualTLS(s) {
			continue
		}
		// applyManualTLS warns about a ref that does not parse.
		if ref, err := types.ParseResourceRefWithDefaults(s.Expose.TLS.Secret, types.ResourceTypeSecret, s.Namespace); err == nil {
			used[use{s.Expose.Host, ref.Namespace + "/" + ref.Name}] = struct{}{}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for host, pairs := range c.manualPairs {
		for source := range pairs {
			if _, ok := used[use{host, source}]; !ok {
				delete(c.manualPairs, host)
				break
			}
		}
	}
}

// applyClientCert resolves Expose.ClientCert.CASecret into the owning
// service's CA pool in the shared ClientCAs registry, so the ingress listener
// verifies client certs for this service's routes against it. Pools are keyed
// by service, not host, so two services sharing a host never affect each
// other's trust.
//
// It reloads only when the ca.crt content changes (keyed on its hash, not the
// secret version, which a rollback can reset). A CA that is deleted, missing,
// or unusable withdraws the service's pool so its routes fail closed (503) —
// never served unauthenticated. A store error that is not "not found" keeps
// the current pool and warns, so a transient store blip doesn't drop mTLS.
func (c *Controller) applyClientCert(ctx context.Context, s *types.Service) {
	if c.cfg.ClientCAs == nil || c.cfg.Secrets == nil {
		return
	}
	host := s.Expose.Host
	id := s.Namespace + "/" + s.Name
	cc := s.Expose.ClientCert

	withdraw := func(kind, msg string, fields ...log.Field) {
		c.cfg.ClientCAs.ForgetService(s.Namespace, s.Name)
		c.mu.Lock()
		delete(c.clientCAApplied, id)
		c.mu.Unlock()
		c.warnManualOnce(host, kind, msg, fields...)
	}

	ref, refErr := types.ParseResourceRefWithDefaults(cc.CASecret, types.ResourceTypeSecret, s.Namespace)
	if refErr != nil || ref.Type != types.ResourceTypeSecret {
		withdraw("ca-ref", "clientCert: caSecret ref invalid; refusing host",
			log.Str("host", host), log.Str("namespace", s.Namespace),
			log.Str("caSecret", cc.CASecret), log.Err(refErr))
		return
	}
	refStr := ref.Namespace + "/" + ref.Name

	c.mu.Lock()
	prev, hadPrev := c.clientCAApplied[id]
	c.mu.Unlock()

	secret, err := c.cfg.Secrets.Get(ctx, ref.Namespace, ref.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			withdraw("ca-lookup", "clientCert: caSecret deleted; refusing host",
				log.Str("host", host), log.Str("namespace", s.Namespace),
				log.Str("caSecret", refStr))
			return
		}
		// Keep the current pool only on a transient error for the *same* ref:
		// if caSecret was repointed to a secret we now can't read, don't go on
		// trusting the CA from the old one.
		if hadPrev && prev.ref == refStr {
			c.warnManualOnce(host, "ca-lookup", "clientCert: caSecret lookup failed; keeping current CA",
				log.Str("host", host), log.Str("namespace", s.Namespace),
				log.Str("caSecret", refStr), log.Err(err))
			return
		}
		withdraw("ca-lookup", "clientCert: caSecret unreadable; refusing host",
			log.Str("host", host), log.Str("namespace", s.Namespace),
			log.Str("caSecret", refStr), log.Err(err))
		return
	}
	pem := secret.Data["ca.crt"]
	if pem == "" {
		withdraw("ca-missing", "clientCert: caSecret missing 'ca.crt'; refusing host",
			log.Str("host", host), log.Str("namespace", s.Namespace),
			log.Str("caSecret", refStr))
		return
	}

	// Reload only when the content, host, or source ref changed. Hash the PEM
	// before parsing, so an unchanged CA costs no x509 work each 2 s pass.
	sum := sha256.Sum256([]byte(pem))
	if hadPrev && prev.hash == sum && prev.host == host && prev.ref == refStr {
		return
	}
	certs := ingress.ParseCACerts([]byte(pem))
	if len(certs) == 0 {
		withdraw("ca-parse", "clientCert: caSecret ca.crt has no usable certificate; refusing host",
			log.Str("host", host), log.Str("namespace", s.Namespace),
			log.Str("caSecret", refStr))
		return
	}
	c.cfg.ClientCAs.SetService(s.Namespace, s.Name, host, certs)
	c.mu.Lock()
	c.clientCAApplied[id] = caApplied{hash: sum, host: host, ref: refStr}
	c.mu.Unlock()
	c.clearManualWarns(host)
	c.cfg.Logger.Info("clientCert: CA pool loaded from secret",
		log.Str("host", host), log.Str("namespace", s.Namespace),
		log.Str("service", s.Name),
		log.Str("caSecret", refStr))
}

// pruneClientCAs forgets the pool for any service that no longer declares a
// clientCert (field removed, or the service is gone), so mTLS turns off on the
// next reconcile. declared holds "<namespace>/<name>" for every service that
// declared clientCert this pass.
func (c *Controller) pruneClientCAs(declared map[string]struct{}) {
	if c.cfg.ClientCAs == nil {
		return
	}
	c.mu.Lock()
	var dropped []string
	for id := range c.clientCAApplied {
		if _, ok := declared[id]; !ok {
			dropped = append(dropped, id)
			delete(c.clientCAApplied, id)
		}
	}
	c.mu.Unlock()
	for _, id := range dropped {
		ns, name, _ := strings.Cut(id, "/")
		c.cfg.ClientCAs.ForgetService(ns, name)
		c.cfg.Logger.Info("clientCert: disabled (clientCert removed)",
			log.Str("namespace", ns), log.Str("service", name))
	}
}

// warnSharedClientCertHosts logs once, on the transition, when a host carries
// both a clientCert route and a plain route: the plain route now requires a
// client cert too (or is refused while the CA is unloaded). Operators enabling
// clientCert on one service of a shared host rarely expect the siblings to
// change, so the surprise is worth a line. The warning clears when the host
// stops being shared, so it fires again if the overlap returns.
func (c *Controller) warnSharedClientCertHosts(clientCertHosts, plainHosts map[string]struct{}) {
	for host := range clientCertHosts {
		if _, shared := plainHosts[host]; !shared {
			delete(c.sharedHostWarned, host)
			continue
		}
		if _, warned := c.sharedHostWarned[host]; warned {
			continue
		}
		c.sharedHostWarned[host] = struct{}{}
		c.cfg.Logger.Warn("clientCert: a plain route shares a host with a clientCert route; the plain route now requires a client certificate on this host",
			log.Str("host", host))
	}
	for host := range c.sharedHostWarned {
		if _, ok := clientCertHosts[host]; !ok {
			delete(c.sharedHostWarned, host)
		}
	}
}

// warnManualOnce emits a Warn-level log no more than once every
// ManualLogRepeat for a given (host, errKind). Subsequent identical
// failures within the window are dropped on the floor — useful because
// the reconciler ticks every 2 s and an unfixed misconfigured Secret
// would otherwise spam the journal.
func (c *Controller) warnManualOnce(host, errKind, msg string, fields ...log.Field) {
	key := host + "::" + errKind
	c.mu.Lock()
	last, seen := c.manualLogged[key]
	now := time.Now()
	if seen && now.Sub(last) < ManualLogRepeat {
		c.mu.Unlock()
		return
	}
	c.manualLogged[key] = now
	c.mu.Unlock()
	c.cfg.Logger.Warn(msg, fields...)
}

// clearManualWarns drops every dedup entry for host. Called on a
// successful push so the operator gets an immediate warning if the
// secret breaks again later (e.g. after a bad rotation).
func (c *Controller) clearManualWarns(host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := host + "::"
	for k := range c.manualLogged {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(c.manualLogged, k)
		}
	}
}

// parseAllowCIDRs parses the source-IP allowlist into networks for the
// route. Entries are validated at cast time; we parse defensively here and
// skip (with a warning) any that fail, rather than dropping the whole route
// — a malformed entry shouldn't silently widen access by yielding an empty
// (allow-all) list, so callers should treat a parse-skip as a tightening.
func parseAllowCIDRs(cidrs []string, host string, logger log.Logger) []*net.IPNet {
	if len(cidrs) == 0 {
		return nil
	}
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil || n == nil {
			if logger != nil {
				logger.Warn("ingress: skipping invalid allowCidrs entry",
					log.Str("host", host), log.Str("cidr", c))
			}
			continue
		}
		out = append(out, n)
	}
	// Every entry was invalid: the route goes from allow-all to deny-all
	// (Route.DenyAll), so say why — otherwise the operator sees only a sudden
	// 403 with no cause.
	if len(out) == 0 && logger != nil {
		logger.Warn("ingress: all allowCidrs entries invalid; denying all traffic to host",
			log.Str("host", host))
	}
	return out
}

// exposedPort returns the service port that expose.port names, by name or
// number. Only a castfile is checked for naming one it declares, so otherwise
// it returns the first.
func exposedPort(s *types.Service) int {
	if len(s.Ports) == 0 {
		return 0
	}
	for _, p := range s.Ports {
		if p.Name == s.Expose.Port || strconv.Itoa(p.Port) == s.Expose.Port {
			return p.Port
		}
	}
	return s.Ports[0].Port
}

// tcpPort returns the declared TCP port with this number, or nil.
func tcpPort(s *types.Service, port int) *types.ServicePort {
	for i := range s.Ports {
		if p := &s.Ports[i]; p.Port == port && !strings.EqualFold(p.Protocol, "udp") {
			return p
		}
	}
	return nil
}

func sameSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

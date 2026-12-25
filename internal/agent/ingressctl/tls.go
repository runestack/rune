package ingressctl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// A host has one stored cert, and may have several services asking for
// different ones. Each pass picks one owner for it by the same rule, so a
// restart picks the same:
//
//  1. the oldest service whose manual secret holds a cert clients accept;
//  2. ACME, if a service asks for it;
//  3. the oldest service whose manual secret at least loads.
//
// With none of those the host keeps the cert it has. A secret that cannot be
// read for now also leaves the host as it is, unless an older service already
// decides it.
//
// The rule only settles which cert a shared host gets. It is no check on who
// may use the host: a service keeps its age when it is moved to another one.

// tlsOwner identifies the cert a host should have: ACME's, or the contents
// of a manual secret. createdAt tells a secret deleted and created again
// from the one before it, since its version starts over.
type tlsOwner struct {
	acme      bool
	source    string // "<namespace>/<name>" of the secret
	version   int
	createdAt int64
}

// manualPair is what a manual secret held for a host when last read.
type manualPair struct {
	version   int
	createdAt int64
	err       error     // why the secret cannot provide a cert, or nil
	wrongHost error     // why its cert does not cover the host, or nil
	from      time.Time // when its cert becomes valid
	until     time.Time // when its cert expires
}

// useless says why clients would reject the pair's cert, or is nil.
func (p manualPair) useless(now time.Time) error {
	switch {
	case p.wrongHost != nil:
		return p.wrongHost
	case now.Before(p.from):
		return fmt.Errorf("cert is not valid until %s", p.from.Format(time.RFC3339))
	case !now.Before(p.until):
		return fmt.Errorf("cert expired at %s", p.until.Format(time.RFC3339))
	}
	return nil
}

// pairKey names a secret as used for a host.
type pairKey struct{ host, source string }

type tlsState struct {
	// owners is whose cert was last put in place for each host. A host whose
	// last write failed has none, as either cert may be stored.
	owners map[string]tlsOwner
	// pairs saves the PEM work while a secret does not change.
	pairs map[pairKey]manualPair
	// requests is what the ACME orchestrator was last asked for.
	requests map[acme.Request]struct{}
	// shared is the last warning about services that ask for different
	// certs on each host.
	shared map[string]sharedWarning
}

// sharedWarning is which services a warning named, and when.
type sharedWarning struct {
	served, unused string
	at             time.Time
}

func newTLSState() tlsState {
	return tlsState{
		owners:   map[string]tlsOwner{},
		pairs:    map[pairKey]manualPair{},
		requests: map[acme.Request]struct{}{},
		shared:   map[string]sharedWarning{},
	}
}

// hostTLS is what the services on one host ask for.
type hostTLS struct {
	host   string
	manual []*types.Service
	acme   []acme.Request
}

// manualSource is a manual service's secret as read in this pass.
type manualSource struct {
	svc    *types.Service
	source string
	secret *types.Secret // nil when it could not be read
	pair   manualPair
	unread bool // it has never been read, so what it holds is not known
}

func (s *manualSource) owner() tlsOwner {
	return tlsOwner{source: s.source, version: s.pair.version, createdAt: s.pair.createdAt}
}

// syncTLS puts each host's cert in place, and has ACME work only on the
// hosts it owns.
func (c *Controller) syncTLS(ctx context.Context, svcs []*types.Service) {
	hosts := c.groupByHost(svcs)
	keep := map[acme.Request]struct{}{}
	pairs := map[pairKey]manualPair{}
	owners := make(map[string]tlsOwner, len(hosts))
	shared := make(map[string]sharedWarning)
	secrets := onceGetter{from: c.cfg.Secrets, read: map[string]secretRead{}}
	for _, h := range hosts {
		c.syncHost(ctx, h, secrets, pairs)
		owner, ok := c.tls.owners[h.host]
		if ok {
			owners[h.host] = owner
		}
		if w, ok := c.tls.shared[h.host]; ok {
			shared[h.host] = w
		}
		if owner.acme {
			for _, r := range h.acme {
				keep[r] = struct{}{}
			}
		}
	}
	c.tls.owners, c.tls.pairs, c.tls.shared = owners, pairs, shared

	if c.cfg.ACME == nil {
		return
	}
	c.forgetACME(func(r acme.Request) bool { _, ok := keep[r]; return !ok })
	for r := range keep {
		c.cfg.ACME.Submit(r)
	}
	c.tls.requests = keep
}

// onceGetter reads each secret once. If one changed between two reads, services
// that name the same secret would seem to disagree.
type onceGetter struct {
	from secretGetter
	read map[string]secretRead
}

type secretRead struct {
	secret *types.Secret
	err    error
}

func (g onceGetter) Get(ctx context.Context, namespace, name string) (*types.Secret, error) {
	key := namespace + "/" + name
	r, ok := g.read[key]
	if !ok {
		r.secret, r.err = g.from.Get(ctx, namespace, name)
		g.read[key] = r
	}
	return r.secret, r.err
}

// groupByHost collects the hosts that want a cert, with their manual
// services oldest first.
func (c *Controller) groupByHost(svcs []*types.Service) []*hostTLS {
	var hosts []*hostTLS
	byHost := map[string]*hostTLS{}
	for _, s := range svcs {
		wantsACME := c.cfg.ACME != nil && s.Expose.TLS.IsACME()
		wantsManual := c.cfg.Secrets != nil && c.cfg.Certs != nil && usesManualTLS(s)
		if !wantsACME && !wantsManual {
			continue
		}
		// As the router and the cert loader spell it, or two spellings of one
		// host would get an owner each and take turns writing its cert.
		host := ingress.NormalizeHost(s.Expose.Host)
		h := byHost[host]
		if h == nil {
			h = &hostTLS{host: host}
			byHost[h.host] = h
			hosts = append(hosts, h)
		}
		if wantsACME {
			h.acme = append(h.acme, acme.Request{Namespace: s.Namespace, Name: s.Name, Host: h.host})
		} else {
			h.manual = append(h.manual, s)
		}
	}
	for _, h := range hosts {
		sort.SliceStable(h.manual, func(i, j int) bool { return olderService(h.manual[i], h.manual[j]) })
	}
	return hosts
}

func olderService(a, b *types.Service) bool {
	var at, bt time.Time
	if a.Metadata != nil {
		at = a.Metadata.CreatedAt
	}
	if b.Metadata != nil {
		bt = b.Metadata.CreatedAt
	}
	if !at.Equal(bt) {
		return at.Before(bt)
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	return a.Name < b.Name
}

// usesManualTLS reports whether s serves a cert from a secret it names.
func usesManualTLS(s *types.Service) bool {
	return s.Expose != nil && s.Expose.TLS != nil &&
		s.Expose.TLS.Mode == types.ExposeTLSModeManual && s.Expose.TLS.Secret != ""
}

// syncHost picks h's owner and writes its cert if that is a manual one not
// in place yet. pairs collects what the secrets hold.
func (c *Controller) syncHost(ctx context.Context, h *hostTLS, secrets secretGetter, pairs map[pairKey]manualPair) {
	var sources []*manualSource
	for _, svc := range h.manual {
		if src := c.readManual(ctx, h.host, svc, secrets); src != nil {
			sources = append(sources, src)
			if !src.unread {
				pairs[pairKey{h.host, src.source}] = src.pair
			}
		}
	}
	have := c.tls.owners[h.host]
	src, hold := pickManual(sources, have, len(h.acme) > 0, time.Now())
	switch {
	case hold:
		if len(h.acme) > 0 || len(sources) > 1 {
			msg := "manual TLS: a secret cannot be read; the host's cert is left as it is"
			if len(h.acme) > 0 && !have.acme {
				msg += ", and ACME is not started for it"
			}
			c.warnManualOnce(h.host, "hold", msg, log.Str("host", h.host))
		}
	case src != nil:
		if src.owner() != have {
			c.storeManual(ctx, h.host, src)
		}
	case len(h.acme) > 0:
		c.tls.owners[h.host] = tlsOwner{acme: true}
	}
	if !hold {
		c.warnShared(h, src, sources)
	}
	inUse := c.tls.owners[h.host].source
	if src != nil && !hold {
		inUse = src.source // even if storing it failed
	}
	c.warnUseless(h.host, inUse, sources)
}

// warnShared reports a host whose services ask for different certs. Only one
// is served, for all of them. src is the manual one served, or nil.
func (c *Controller) warnShared(h *hostTLS, src *manualSource, sources []*manualSource) {
	served := ""
	var unused []string
	if src != nil {
		served = src.svc.Namespace + "/" + src.svc.Name
	}
	for _, r := range h.acme {
		name := r.Namespace + "/" + r.Name
		if src != nil {
			unused = append(unused, name)
		} else if served == "" {
			served = name
		}
	}
	for _, s := range sources {
		if src == nil || s.source != src.source {
			unused = append(unused, s.svc.Namespace+"/"+s.svc.Name)
		}
	}
	if served == "" || len(unused) == 0 {
		return
	}
	others := strings.Join(unused, ", ")
	last := c.tls.shared[h.host]
	if last.served == served && last.unused == others && time.Since(last.at) < ManualLogRepeat {
		return
	}
	c.tls.shared[h.host] = sharedWarning{served: served, unused: others, at: time.Now()}
	c.cfg.Logger.Warn("ingress: services on the same host ask for different certs; only one is served",
		log.Str("host", h.host), log.Str("certFrom", served), log.Str("notUsedFrom", others))
}

// pickManual returns the source that owns the host, or nil when none does
// and ACME may. hold means that depends on a secret that cannot be read, so
// the host must stay as it is.
func pickManual(sources []*manualSource, have tlsOwner, acmeToo bool, now time.Time) (src *manualSource, hold bool) {
	var fallback *manualSource
	unread := false
	for _, s := range sources {
		switch {
		case s.unread:
			unread = true
		case s.pair.err != nil:
		case s.pair.useless(now) != nil:
			if fallback == nil {
				fallback = s
			}
		default:
			// An older service's secret may turn out to be good.
			return s, (unread && have.source != s.source) || (s.secret == nil && have != s.owner())
		}
	}
	if unread {
		return nil, true
	}
	if acmeToo || fallback == nil {
		return nil, false
	}
	return fallback, fallback.secret == nil && have != fallback.owner()
}

// storeManual puts src's cert in place for host.
func (c *Controller) storeManual(ctx context.Context, host string, src *manualSource) {
	fields := []log.Field{
		log.Str("host", host),
		log.Str("namespace", src.svc.Namespace),
		log.Str("secret", src.source),
		log.Int("secretVersion", src.pair.version),
	}
	// Before the write, or an issuance in progress could land on top of it.
	c.forgetACME(func(r acme.Request) bool { return r.Host == host })
	set := c.cfg.Certs.Set
	if c.cfg.ACME != nil {
		set = c.cfg.ACME.Replace
	}
	if err := set(ctx, host, []byte(src.secret.Data["tls.crt"]), []byte(src.secret.Data["tls.key"])); err != nil {
		delete(c.tls.owners, host) // so the next pass tries again
		c.warnManualOnce(host, "cert-set", "manual TLS: cert store Set failed", append(fields, log.Err(err))...)
		return
	}
	c.tls.owners[host] = src.owner()
	// The next failure, if there is one, logs at once.
	c.clearManualWarns(host)
	c.cfg.Logger.Info("manual TLS: cert loaded from secret", fields...)
}

// warnUseless reports the host's manual certs that clients would reject.
// inUse is the secret whose cert the host has, if any.
func (c *Controller) warnUseless(host, inUse string, sources []*manualSource) {
	for _, s := range sources {
		if s.unread || s.pair.err != nil {
			continue
		}
		why := s.pair.useless(time.Now())
		if why == nil {
			continue
		}
		msg := "manual TLS: clients would reject the secret's cert; not used, as the host has another source"
		if s.source == inUse {
			msg = "manual TLS: clients will reject the secret's cert; still served, as the host has no other source"
		}
		c.warnManualOnce(host, "useless:"+s.source, msg,
			log.Str("host", host),
			log.Str("namespace", s.svc.Namespace),
			log.Str("secret", s.source),
			log.Err(why))
	}
}

// forgetACME drops the submitted requests that match, whose retries and
// renewals would otherwise go on.
func (c *Controller) forgetACME(match func(acme.Request) bool) {
	for r := range c.tls.requests {
		if match(r) {
			c.cfg.ACME.Forget(r)
			delete(c.tls.requests, r)
			c.cfg.Logger.Info("ingress: ACME request dropped",
				log.Str("host", r.Host), log.Str("namespace", r.Namespace), log.Str("name", r.Name))
		}
	}
}

// readManual reads the Secret that s names for host from secrets, or returns
// nil if the reference is not one to a secret.
//
// Expose.TLS.Secret accepts the three canonical resource-ref shapes
// (see types.ParseResourceRefWithDefaults): bare name, ns/name
// shorthand, FQDN secret ref. Non-secret types are rejected.
//
// Until a missing secret appears the ingress route is still applied, so HTTP
// works; TLS handshakes surface "no cert for host".
func (c *Controller) readManual(ctx context.Context, host string, s *types.Service, secrets secretGetter) *manualSource {
	ref, refErr := types.ParseResourceRefWithDefaults(s.Expose.TLS.Secret, types.ResourceTypeSecret, s.Namespace)
	if refErr != nil {
		c.warnManualOnce(host, "ref-parse", "manual TLS: secret ref parse failed",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", s.Expose.TLS.Secret),
			log.Err(refErr))
		return nil
	}
	if ref.Type != types.ResourceTypeSecret {
		c.warnManualOnce(host, "ref-not-secret", "manual TLS: ref is not a secret",
			log.Str("host", host),
			log.Str("namespace", s.Namespace),
			log.Str("secret", s.Expose.TLS.Secret),
			log.Str("refType", string(ref.Type)))
		return nil
	}
	src := &manualSource{svc: s, source: ref.Namespace + "/" + ref.Name}
	fields := []log.Field{log.Str("host", host), log.Str("namespace", s.Namespace), log.Str("secret", src.source)}
	prev, known := c.tls.pairs[pairKey{host, src.source}]
	secret, err := secrets.Get(ctx, ref.Namespace, ref.Name)
	if err != nil {
		c.warnManualOnce(host, "secret-lookup", "manual TLS: secret lookup failed", append(fields, log.Err(err))...)
		// A secret written under another master key stays unreadable until it is
		// replaced, so waiting for it would leave the host without a cert.
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, repos.ErrUndecryptable) {
			src.pair = manualPair{err: err}
		} else {
			src.pair, src.unread = prev, !known
		}
		return src
	}
	src.secret = secret
	if known && prev.version == secret.Version && prev.createdAt == secret.CreatedAt.UnixNano() {
		src.pair = prev
	} else {
		src.pair = readPair(host, secret)
		c.mu.Lock()
		delete(c.manualLogged, host+"::bad-pair:"+src.source) // report each bad version at once
		delete(c.manualLogged, host+"::useless:"+src.source)
		c.mu.Unlock()
	}
	fields = append(fields, log.Int("secretVersion", secret.Version))
	switch {
	case errors.Is(src.pair.err, errNoPair):
		c.warnManualOnce(host, "missing-keys", "manual TLS: secret missing tls.crt/tls.key data keys", fields...)
	case src.pair.err != nil:
		c.warnManualOnce(host, "bad-pair:"+src.source,
			"manual TLS: secret's tls.crt and tls.key do not load as a pair; not stored, the host keeps any cert it had",
			append(fields, log.Err(src.pair.err))...)
	}
	return src
}

var errNoPair = errors.New("no tls.crt or tls.key")

// readPair returns what secret holds for host. The cert store writes before
// it loads, so a pair that does not load must not reach it: it would replace
// the cert being served.
func readPair(host string, secret *types.Secret) manualPair {
	pair := manualPair{version: secret.Version, createdAt: secret.CreatedAt.UnixNano()}
	cert, key := secret.Data["tls.crt"], secret.Data["tls.key"]
	if cert == "" || key == "" {
		pair.err = errNoPair
		return pair
	}
	kp, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		pair.err = err
		return pair
	}
	pair.from, pair.until = kp.Leaf.NotBefore, kp.Leaf.NotAfter
	pair.wrongHost = kp.Leaf.VerifyHostname(host)
	return pair
}

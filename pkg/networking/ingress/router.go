package ingress

import (
	"net"
	"sort"
	"strings"
	"sync"
)

// Route is the resolved upstream for a Host header at request time.
// The router does not own selection of a specific endpoint — that
// is the data plane's job. The router only resolves Host -> service.
type Route struct {
	// Host is the lowercased exact-match hostname.
	Host string
	// Namespace + Service identify the upstream service.
	Namespace string
	Service   string
	// Port is the service-level port to dial.
	Port int
	// Path is an optional path prefix; empty matches all.
	Path string
	// AllowCIDRs, when non-empty, restricts inbound connections to these
	// parsed source networks (matched against the real TCP peer). Empty =
	// no restriction. Parsed once at Apply time so the request path does no
	// parsing.
	AllowCIDRs []*net.IPNet
	// DenyAll makes PeerAllowed refuse every peer, regardless of AllowCIDRs.
	// Set when a service configured a non-empty allowCidrs but none of its
	// entries parsed: an empty AllowCIDRs would otherwise read as allow-all
	// and silently widen access past what the operator asked for.
	DenyAll bool
	// RequireClientCert is true when the service declares expose.clientCert
	// (inbound mTLS). Carried on the route — independent of whether the CA
	// pool has loaded — so the listener can fail CLOSED: refuse plaintext
	// (:80) and refuse :443 when the per-host CA pool isn't registered yet,
	// instead of serving the origin unauthenticated.
	RequireClientCert bool
	// HostRequiresClientCert is true when some service on this route's host
	// declares clientCert, even if this route's own service does not. It makes a
	// plain sibling route on a protected host fail CLOSED against the host's CA
	// union. Apply derives it from RequireClientCert over the normalized host, so
	// callers set only RequireClientCert; the requirement and the route then swap
	// in one Apply, with no window where one is live and the other is not.
	HostRequiresClientCert bool
}

// Router is a host-keyed lookup for resolved upstream routes.
// Apply replaces the entire route table atomically. Match is wait-free
// for readers (RWMutex).
type Router struct {
	mu     sync.RWMutex
	byHost map[string][]Route // host -> routes sorted by len(Path) desc
}

// NewRouter returns an empty Router.
func NewRouter() *Router {
	return &Router{byHost: map[string][]Route{}}
}

// Apply replaces the route table with routes. The input is copied;
// the caller may reuse the slice. Hosts are normalized to lowercase
// and stripped of leading dots.
func (r *Router) Apply(routes []Route) {
	byHost := make(map[string][]Route, len(routes))
	for _, rt := range routes {
		h := normalizeHost(rt.Host)
		if h == "" || rt.Service == "" || rt.Port == 0 {
			continue
		}
		rt.Host = h
		byHost[h] = append(byHost[h], rt)
	}
	// Derive HostRequiresClientCert here, after normalization, so every route on
	// a host where any service declares clientCert fails closed — including a
	// plain sibling, and regardless of how the declaring service spelled its host
	// (case, a port suffix, a leading dot). Deriving it anywhere that normalizes
	// differently (e.g. a caller lowercasing only) leaves a sibling served
	// unauthenticated until the CA loads.
	protected := make(map[string]bool, len(byHost))
	for h, s := range byHost {
		for i := range s {
			if s[i].RequireClientCert {
				protected[h] = true
				break
			}
		}
	}
	for h := range byHost {
		s := byHost[h]
		if protected[h] {
			for i := range s {
				s[i].HostRequiresClientCert = true
			}
		}
		sort.Slice(s, func(i, j int) bool {
			return len(s[i].Path) > len(s[j].Path)
		})
		byHost[h] = s
	}
	r.mu.Lock()
	r.byHost = byHost
	r.mu.Unlock()
}

// Match returns the first route whose host (and optional path
// prefix) match. ok=false when no route matches.
func (r *Router) Match(host, path string) (Route, bool) {
	h := normalizeHost(host)
	r.mu.RLock()
	candidates := r.byHost[h]
	r.mu.RUnlock()
	for _, c := range candidates {
		if c.Path == "" || strings.HasPrefix(path, c.Path) {
			return c, true
		}
	}
	return Route{}, false
}

// PeerAllowed reports whether a connection from peerIP may proceed under
// this route's source-IP allowlist. An empty allowlist means "no
// restriction" (allow all) — never deny-all. A non-nil allowlist with no
// match denies. A nil/unparseable peerIP denies when an allowlist is set
// (fail closed: we can't prove the source is trusted).
func (rt Route) PeerAllowed(peerIP net.IP) bool {
	if rt.DenyAll {
		return false
	}
	if len(rt.AllowCIDRs) == 0 {
		return true
	}
	if peerIP == nil {
		return false
	}
	for _, n := range rt.AllowCIDRs {
		if n != nil && n.Contains(peerIP) {
			return true
		}
	}
	return false
}

// Hosts returns a sorted snapshot of all hostnames in the table.
// Useful for the certificate loader to know what to pre-fetch.
func (r *Router) Hosts() []string {
	r.mu.RLock()
	out := make([]string, 0, len(r.byHost))
	for h := range r.byHost {
		out = append(out, h)
	}
	r.mu.RUnlock()
	sort.Strings(out)
	return out
}

// NormalizeHost canonicalizes a host the way the router and the mTLS gate do, so
// callers that group or compare hosts (e.g. the controller's shared-host check)
// match the route table exactly.
func NormalizeHost(h string) string { return normalizeHost(h) }

// normalizeHost strips a leading "." (some operators write
// ".example.com"), lowercases ASCII, and drops a port suffix.
func normalizeHost(h string) string {
	if i := strings.IndexByte(h, ':'); i >= 0 {
		h = h[:i]
	}
	h = strings.TrimPrefix(h, ".")
	return strings.ToLower(h)
}

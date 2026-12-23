package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/types"
)

// freshFn is the dataplane's "is the watch stream within the staleness
// budget?" predicate. The proxy refuses new connections when fresh()
// returns false (fail-closed behavior on prolonged watch disconnect).
type freshFn func() bool

// policyEvalFn evaluates network policy for a connection landing on
// serviceID from srcIP, addressed to dstIP, on (port, proto). Nil
// means "no policy enforcement wired in" (treated as allow). The
// Subsystem owns the real implementation and resolves srcIP ->
// identity through the LocalInstances table internally.
//
// dstIP is the address the client actually dialled (the service VIP).
// It is what a CIDR egress peer matches against — on this path the
// VIP is the packet's real destination.
type policyEvalFn func(serviceID string, srcIP, dstIP net.IP, port int, proto string) policy.Result

// listenerKey identifies a single VIP+port+protocol listener.
type listenerKey struct {
	serviceID string
	port      int
	protocol  string // "tcp" or "udp"
}

// ProxyManager owns the set of per-VIP listeners and supervises their
// lifecycle. It is the dataplane's only network-facing component.
type ProxyManager struct {
	cfg     Config
	cache   *Cache
	metrics *Metrics
	gauges  *serviceGauges
	fresh   freshFn
	eval    policyEvalFn

	withdrawals *withdrawals

	mu        sync.Mutex
	stopped   bool
	listeners map[listenerKey]*listener
	services  map[string]*types.Service // serviceID -> last-known spec
	draining  sync.WaitGroup            // closed listeners whose connections are still open

	cut    context.Context // parent of each listener's cut
	cutAll context.CancelFunc

	// stopping is cancelled when runed stops.
	stopping  context.Context
	beginStop context.CancelFunc
	// idleAtStop is how long a connection may carry nothing once runed stops.
	idleAtStop time.Duration

	handoffs handoffs

	listenersOpened atomic.Uint64
}

func newProxyManager(cfg Config, cache *Cache, m *Metrics, gauges *serviceGauges, fresh freshFn, eval policyEvalFn) *ProxyManager {
	pm := &ProxyManager{
		cfg:       cfg,
		cache:     cache,
		metrics:   m,
		gauges:    gauges,
		fresh:     fresh,
		eval:      eval,
		listeners: make(map[listenerKey]*listener),
		services:  make(map[string]*types.Service),

		idleAtStop: defaultIdleAtStop,
	}
	pm.withdrawals = newWithdrawals(cache, func(serviceID string) time.Duration {
		pm.mu.Lock()
		defer pm.mu.Unlock()
		return max(pm.services[serviceID].DrainWindow(), minStandstill)
	})
	pm.cut, pm.cutAll = context.WithCancel(context.Background())
	pm.stopping, pm.beginStop = context.WithCancel(context.Background())
	return pm
}

// PortReserved reports whether port is in the dataplane's reserved set
// (ingress-owned ports on an edge node, typically 80/443). Exported so
// the ingress controller shares one definition of "reserved port"
// rather than carrying its own copy.
func PortReserved(reserved []int, port int) bool {
	for _, r := range reserved {
		if r == port {
			return true
		}
	}
	return false
}

// Register reconciles listeners for svc. Adds new listeners for new
// ports, removes listeners for removed ports, leaves unchanged ones
// alone. Returns the first failure if any port couldn't bind.
func (pm *ProxyManager) Register(svc *types.Service) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.stopped {
		return errors.New("dataplane: proxy stopped")
	}
	if svc.ID == "" {
		return errors.New("dataplane: service has no ID")
	}

	bindIP, err := pm.bindIPFor(svc)
	if err != nil {
		return err
	}
	before := pm.services[svc.ID]
	pm.services[svc.ID] = svc

	wantKeys := map[listenerKey]struct{}{}
	for _, p := range svc.Ports {
		proto := normalizeProtocol(p.Protocol)
		// In dev mode every service and the ingress share 127.0.0.1, so the
		// ingress can't tell whose connection it received.
		if pm.cfg.Mode == ModeDev && pm.ingressListens(proto, p.Port) {
			if !hasPort(before, p.Port) {
				pm.cfg.Logger.Warn("the ingress uses this port in dev mode, so the service can't be reached on it from other services; give it another port",
					log.Str("namespace", svc.Namespace), log.Str("service", svc.Name), log.Int("port", p.Port))
			}
			continue
		}
		key := listenerKey{serviceID: svc.ID, port: p.Port, protocol: proto}
		if _, repeated := wantKeys[key]; repeated {
			continue // the first port with this number wins
		}
		wantKeys[key] = struct{}{}
		if ln, exists := pm.listeners[key]; exists {
			ln.dial.Store(dialSpecOf(svc, p))
			continue
		}
		ln, err := pm.openListener(svc, p, proto, bindIP)
		if err != nil {
			return fmt.Errorf("dataplane: listen %s/%d (%s): %w", proto, p.Port, bindIP, err)
		}
		pm.listeners[key] = ln
		pm.gauges.listenerOpened(svc.ID, proto)
	}

	pm.drainLocked(pm.closeListenersLocked(svc.ID, wantKeys), nil)
	return nil
}

// Unregister closes all listeners for serviceID and returns without waiting
// for their connections. It calls drained once those have finished or run
// out of time.
func (pm *ProxyManager) Unregister(serviceID string, drained func()) {
	pm.mu.Lock()
	closed := pm.closeListenersLocked(serviceID, nil)
	pm.drainLocked(closed, drained)
	delete(pm.services, serviceID)
	pm.mu.Unlock()
	if len(closed) == 0 {
		drained()
	}
}

// closeListenersLocked closes serviceID's listeners except those in keep,
// and returns them.
func (pm *ProxyManager) closeListenersLocked(serviceID string, keep map[listenerKey]struct{}) []*listener {
	var closed []*listener
	for key, ln := range pm.listeners {
		if key.serviceID != serviceID {
			continue
		}
		if _, ok := keep[key]; ok {
			continue
		}
		ln.close()
		closed = append(closed, ln)
		delete(pm.listeners, key)
		pm.gauges.listenerClosed(serviceID, key.protocol)
	}
	return closed
}

// drainLocked waits for closed listeners' connections in the background,
// then calls drained. One goroutine applies every service's changes, so
// waiting there would hold up other services' policy updates.
func (pm *ProxyManager) drainLocked(closed []*listener, drained func()) {
	if len(closed) == 0 {
		return
	}
	pm.draining.Go(func() {
		var conns sync.WaitGroup
		for _, ln := range closed {
			conns.Go(func() { ln.waitDrained(pm.cfg.DrainTimeout) })
		}
		conns.Wait()
		if drained != nil {
			drained()
		}
	})
}

// Shutdown closes all listeners, draining for at most ctx's deadline.
func (pm *ProxyManager) Shutdown(ctx context.Context) {
	pm.mu.Lock()
	pm.stopped = true
	all := pm.listeners
	pm.listeners = map[listenerKey]*listener{}
	pm.mu.Unlock()
	pm.beginStop()

	deadline := pm.cfg.DrainTimeout
	if d, ok := ctx.Deadline(); ok {
		if remaining := time.Until(d); remaining < deadline {
			deadline = remaining
		}
	}
	deadline = max(deadline, 100*time.Millisecond)
	for _, ln := range all {
		ln.close()
		pm.draining.Go(func() { ln.waitDrained(deadline) })
	}
	// Drains already under way can have longer left. They end now too, or
	// runed would exit with their VIPs still on the node.
	defer time.AfterFunc(deadline, pm.cutAll).Stop()
	pm.draining.Wait()
}

// Snapshot returns one entry per active listener for diagnostics.
func (pm *ProxyManager) Snapshot() []ListenerSummary {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	out := make([]ListenerSummary, 0, len(pm.listeners))
	for k, ln := range pm.listeners {
		out = append(out, ListenerSummary{
			ServiceID:  k.serviceID,
			Port:       k.port,
			TargetPort: types.Endpoint{}.TargetPortFor(ln.dial.Load().port),
			Protocol:   k.protocol,
			Addr:       ln.addr,
			Active:     ln.activeConns(),
		})
	}
	return out
}

// ListenerSummary is the diagnostic view of a single listener.
type ListenerSummary struct {
	ServiceID string
	Port      int
	// TargetPort is the upstream container port this listener dials.
	// Defaults to Port when the service spec leaves TargetPort unset.
	TargetPort int
	Protocol   string
	Addr       string
	Active     int64
}

// bindIPFor returns the local interface IP the listener should bind.
// In dev mode that's 127.0.0.1; in production it's the service's VIP.
func (pm *ProxyManager) bindIPFor(svc *types.Service) (net.IP, error) {
	if pm.cfg.Mode == ModeDev {
		return net.ParseIP("127.0.0.1"), nil
	}
	if svc.Discovery == nil || svc.Discovery.VIP == "" {
		return nil, fmt.Errorf("dataplane: service %s has no VIP (allocator not run?)", svc.ID)
	}
	ip := net.ParseIP(svc.Discovery.VIP)
	if ip == nil {
		return nil, fmt.Errorf("dataplane: service %s has invalid VIP %q", svc.ID, svc.Discovery.VIP)
	}
	return ip, nil
}

// ingressListens reports whether the ingress listens on this port on every
// address of the node. It only uses TCP.
func (pm *ProxyManager) ingressListens(proto string, port int) bool {
	return proto == "tcp" && PortReserved(pm.cfg.ReservedHostPorts, port)
}

func hasPort(svc *types.Service, port int) bool {
	return svc != nil && slices.ContainsFunc(svc.Ports, func(p types.ServicePort) bool { return p.Port == port })
}

// openListener binds the socket and starts the accept goroutine.
func (pm *ProxyManager) openListener(svc *types.Service, p types.ServicePort, proto string, bindIP net.IP) (*listener, error) {
	addr := net.JoinHostPort(bindIP.String(), strconv.Itoa(p.Port))
	localNode := ""
	if pm.cfg.Node != nil {
		localNode = pm.cfg.Node.NodeID()
	}

	l := &listener{
		gen:         pm.listenersOpened.Add(1),
		key:         listenerKey{serviceID: svc.ID, port: p.Port, protocol: proto},
		serviceID:   svc.ID,
		service:     metaOf(svc).ident,
		servicePort: p.Port,
		addr:        addr,
		log:         pm.cfg.Logger.WithComponent("proxy"),
		cache:       pm.cache,
		metrics:     pm.metrics,
		fresh:       pm.fresh,
		eval:        pm.eval,
		withdrawals: pm.withdrawals,
		localNode:   localNode,
		drain:       pm.cfg.DrainTimeout,
		stop:        make(chan struct{}),
	}
	l.cut, l.cutOpen = context.WithCancel(pm.cut)
	l.stopping, l.idleAtStop = pm.stopping, pm.idleAtStop
	l.dial.Store(dialSpecOf(svc, p))
	if proto == "udp" {
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return nil, err
		}
		l.udp = pc
		l.wg.Add(1)
		go l.serveUDP()
	} else {
		var nl net.Listener
		var err error
		if pm.ingressListens(proto, p.Port) {
			nl, err = pm.handoffs.listen(bindIP, p.Port)
		} else {
			nl, err = net.Listen("tcp", addr)
		}
		if err != nil {
			return nil, err
		}
		l.tcp = nl
		l.wg.Add(1)
		go l.serveTCP()
	}
	pm.cfg.Logger.Info("proxy listener opened",
		log.Str("service_id", svc.ID),
		log.Str("addr", addr),
		log.Str("protocol", proto),
	)
	return l, nil
}

// dialSpec is what a listener needs from the spec to choose where a
// connection goes. It can change while the listener stays open.
type dialSpec struct {
	port types.ServicePort
	pref string // locality preference
}

func dialSpecOf(svc *types.Service, p types.ServicePort) *dialSpec {
	d := &dialSpec{port: p}
	if svc.Discovery != nil {
		d.pref = svc.Discovery.LocalityPreference
	}
	return d
}

func normalizeProtocol(p string) string {
	switch strings.ToLower(p) {
	case "udp":
		return "udp"
	default:
		return "tcp"
	}
}

// remoteIP extracts the source IP from a net.Addr (TCP or UDP).
// Returns nil for unsupported address types.
func remoteIP(a net.Addr) net.IP {
	switch v := a.(type) {
	case *net.TCPAddr:
		return v.IP
	case *net.UDPAddr:
		return v.IP
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// listener is a single VIP+port+protocol bind. The accept loop runs
// in its own goroutine; closing stop and the underlying socket causes
// the loop to exit.
type listener struct {
	key         listenerKey
	serviceID   string
	service     types.NamespacedName // labels its metrics
	servicePort int
	dial        atomic.Pointer[dialSpec]
	addr        string
	log         log.Logger
	cache       *Cache
	metrics     *Metrics
	denied      deniedLog
	fresh       freshFn
	eval        policyEvalFn
	withdrawals *withdrawals
	localNode   string
	drain       time.Duration

	tcp net.Listener
	udp net.PacketConn

	stopOnce sync.Once
	stop     chan struct{}
	holdMu   sync.Mutex // orders close against connections the ingress opens

	gen uint64 // tells it from an earlier listener for the same port

	// cut is cancelled when the drain runs out, which ends every connection
	// still open.
	cut     context.Context
	cutOpen context.CancelFunc

	stopping   context.Context // runed is stopping
	idleAtStop time.Duration

	active int64 // active connections (atomic)
	// wg counts the accept loop too, so shutdown can't miss a connection it
	// accepted just before closing.
	wg sync.WaitGroup
}

func (l *listener) activeConns() int64 { return atomic.LoadInt64(&l.active) }

// close stops accepting connections. Those already open carry on.
func (l *listener) close() {
	l.stopOnce.Do(func() {
		l.holdMu.Lock()
		close(l.stop)
		l.holdMu.Unlock()
		if l.tcp != nil {
			_ = l.tcp.Close()
		}
		if l.udp != nil {
			_ = l.udp.Close()
		}
	})
}

func (l *listener) closed() bool {
	select {
	case <-l.stop:
		return true
	default:
		return false
	}
}

// waitDrained waits up to timeout for a closed listener's connections to
// finish, and then closes the ones still open.
func (l *listener) waitDrained(timeout time.Duration) {
	done := make(chan struct{})
	go func() { l.wg.Wait(); close(done) }()
	expired, cancel := context.WithTimeout(l.cut, timeout)
	defer cancel()
	select {
	case <-done:
	case <-expired.Done():
		l.log.Warn("listener drain timeout, closing the connections still open",
			log.Str("addr", l.addr),
			log.F("active", atomic.LoadInt64(&l.active)),
		)
	}
	// Wait for them: the caller may take the VIP off this node next, and then
	// nobody hears that their connection was closed.
	l.cutOpen()
	<-done
}

// reset closes conns so that their peers see an error. After a normal close, a
// half-finished download can look complete. Whoever closes one first, it's a
// reset, because all of them are marked before any is closed.
func reset(conns ...net.Conn) {
	for _, c := range conns {
		if tcp, ok := c.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

// serveTCP is the per-listener accept loop.
func (l *listener) serveTCP() {
	defer l.wg.Done()
	for {
		conn, err := l.tcp.Accept()
		if err != nil {
			select {
			case <-l.stop:
				return
			default:
			}
			// Transient accept errors (rare): log and continue.
			if !errors.Is(err, net.ErrClosed) {
				l.log.Warn("tcp accept failed", log.Err(err))
			}
			return
		}
		l.wg.Add(1)
		atomic.AddInt64(&l.active, 1)
		l.metrics.incActive(l.service, "tcp")
		go func(c net.Conn) {
			defer l.wg.Done()
			defer atomic.AddInt64(&l.active, -1)
			defer l.metrics.decActive(l.service, "tcp")
			l.handleTCP(c)
		}(conn)
	}
}

// handleTCP picks an endpoint, dials it, and proxies bytes both ways.
func (l *listener) handleTCP(client net.Conn) {
	defer client.Close()

	if !l.admit(remoteIP(client.RemoteAddr()), remoteIP(client.LocalAddr())) {
		return
	}
	ep, target, ok := l.choose()
	if !ok {
		return
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	upstream, err := dialer.DialContext(l.cut, "tcp", target)
	if err != nil {
		l.metrics.incTotal(l.service, "tcp", "dial_failed")
		l.log.Warn("upstream dial failed",
			log.Str("target", target),
			log.Str("service_id", l.serviceID),
			log.Err(err),
		)
		return
	}
	defer upstream.Close()
	defer l.withdrawals.track(l.serviceID, ep, client, upstream)()
	stopCut := context.AfterFunc(l.cut, func() { reset(client, upstream) })
	defer stopCut()
	ended := make(chan struct{})
	defer close(ended)
	var clientSpokeLast atomic.Bool
	stopIdle := context.AfterFunc(l.stopping, func() {
		closeWhenIdle(l.idleAtStop, ended, clientSpokeLast.Load, func() { reset(client, upstream) }, client, upstream)
	})
	defer stopIdle()

	l.metrics.incTotal(l.service, "tcp", "ok")
	pipe(l.cut, client, upstream, &clientSpokeLast)
}

// defaultIdleAtStop is how long a connection may carry nothing once runed
// stops. An idle connection, such as one kept in a pool, would otherwise hold
// up the stop for the whole drain, and every service is unreachable meanwhile.
var defaultIdleAtStop = 2 * time.Second

// closeWhenIdle calls end once none of conns has carried data for limit,
// unless the client spoke last: then it is probably waiting for an answer,
// such as a slow query's, and gets the whole drain. It returns soon after
// ended closes; until then it touches only conns.
func closeWhenIdle(limit time.Duration, ended <-chan struct{}, clientSpokeLast func() bool, end func(), conns ...net.Conn) {
	tick := time.NewTicker(limit / 8)
	defer tick.Stop()
	for {
		select {
		case <-ended:
			return
		case <-tick.C:
		}
		idle := !clientSpokeLast()
		for _, c := range conns {
			idle = idle && idleFor(c) >= limit
		}
		if idle {
			end()
			return
		}
	}
}

// admit reports whether a connection from src to dst may go on, recording
// why not.
func (l *listener) admit(src, dst net.IP) bool {
	if !l.fresh() {
		l.metrics.incTotal(l.service, "tcp", "stale_watch")
		// The ingress asks once per request, so this can come in bursts.
		write := l.log.Debug
		if ok, _ := l.denied.allow("stale watch", time.Now()); ok {
			write = l.log.Warn
		}
		write("rejecting connection: watch stream stale",
			log.Str("service_id", l.serviceID),
		)
		return false
	}
	if l.eval == nil {
		return true
	}
	res := l.eval(l.serviceID, src, dst, l.servicePort, "tcp")
	if l.closed() {
		return false // the policy may already have been dropped
	}
	if res.Decision == policy.DecisionDeny {
		l.recordDenied(res, src, "tcp")
		return false
	}
	if res.Decision == policy.DecisionAllow {
		l.metrics.incPolicyAllow(l.service, l.deniedBy(res))
	}
	return true
}

// choose picks a healthy instance and returns it with its address.
func (l *listener) choose() (types.Endpoint, string, bool) {
	healthy, ok := l.cache.Healthy(l.serviceID)
	if !ok || len(healthy) == 0 {
		l.metrics.incTotal(l.service, "tcp", "no_endpoints")
		return types.Endpoint{}, "", false
	}
	dial := l.dial.Load()
	ep, picked := selectEndpoint(healthy, dial.pref, l.localNode)
	if !picked {
		l.metrics.incTotal(l.service, "tcp", "no_local_endpoint")
		return types.Endpoint{}, "", false
	}
	return ep, net.JoinHostPort(ep.IP, strconv.Itoa(ep.TargetPortFor(dial.port))), true
}

// ingressTarget chooses an instance for one request the ingress received, and
// returns the address the ingress dials it by through dialIngress. A pooled
// connection then serves whichever requests were given that instance, rather
// than tying them all to one. With checkPolicy, the policy sees the request as
// coming from the listener's own address, as it did when the ingress dialled
// that address.
func (l *listener) ingressTarget(checkPolicy bool) (string, bool) {
	if checkPolicy {
		self := net.ParseIP(hostOf(l.addr))
		if !l.admit(self, self) {
			return "", false
		}
	}
	ep, target, ok := l.choose()
	if !ok {
		return "", false
	}
	l.metrics.incTotal(l.service, "tcp", "ok")
	_, port, _ := net.SplitHostPort(target)
	return ingressAddr(l.serviceID, l.servicePort, l.gen, ep.IP, port), true
}

func hostOf(addr string) string {
	host, _, _ := net.SplitHostPort(addr)
	return host
}

// ingressTarget chooses an instance of serviceID for one request the ingress
// received on the service's port. It reports false if the service has no
// listener on that port yet, or nothing it may reach.
func (pm *ProxyManager) ingressTarget(serviceID string, port int, checkPolicy bool) (string, bool) {
	pm.mu.Lock()
	l := pm.listeners[listenerKey{serviceID: serviceID, port: port, protocol: "tcp"}]
	pm.mu.Unlock()
	if l == nil || l.closed() {
		return "", false
	}
	return l.ingressTarget(checkPolicy)
}

// deniedBy names the service whose policy produced res — the source
// service for an egress decision, the destination for ingress. The
// listener's own service is the fallback. Without this an egress
// denial is recorded against its victim, sending the operator to the
// wrong spec.
func (l *listener) deniedBy(res policy.Result) string {
	if res.PolicyOwner.Name != "" {
		return res.PolicyOwner.Name
	}
	return l.service.Name
}

// serveUDP is a single goroutine reading datagrams and forwarding
// each to a freshly-selected endpoint. We don't maintain per-flow
// state (no source-IP affinity) — the spec deliberately starts
// stateless.
func (l *listener) serveUDP() {
	defer l.wg.Done()
	buf := make([]byte, 64*1024)
	for {
		n, src, err := l.udp.ReadFrom(buf)
		if err != nil {
			select {
			case <-l.stop:
				return
			default:
			}
			if !errors.Is(err, net.ErrClosed) {
				l.log.Warn("udp read failed", log.Err(err))
			}
			return
		}
		l.metrics.incActive(l.service, "udp")
		atomic.AddInt64(&l.active, 1)
		l.wg.Add(1)
		// Copy buffer because we'll dispatch and reuse buf.
		pkt := append([]byte(nil), buf[:n]...)
		go func(payload []byte, from net.Addr) {
			defer l.wg.Done()
			defer atomic.AddInt64(&l.active, -1)
			defer l.metrics.decActive(l.service, "udp")
			l.handleUDP(payload, from)
		}(pkt, src)
	}
}

func (l *listener) handleUDP(payload []byte, from net.Addr) {
	if !l.fresh() {
		l.metrics.incTotal(l.service, "udp", "stale_watch")
		return
	}
	if l.eval != nil {
		src := remoteIP(from)
		var dst net.IP
		if l.udp != nil {
			dst = remoteIP(l.udp.LocalAddr())
		}
		res := l.eval(l.serviceID, src, dst, l.servicePort, "udp")
		if l.closed() {
			return // the policy may already have been dropped
		}
		if res.Decision == policy.DecisionDeny {
			l.recordDenied(res, src, "udp")
			return
		}
		if res.Decision == policy.DecisionAllow {
			l.metrics.incPolicyAllow(l.service, l.deniedBy(res))
		}
	}
	healthy, ok := l.cache.Healthy(l.serviceID)
	if !ok || len(healthy) == 0 {
		l.metrics.incTotal(l.service, "udp", "no_endpoints")
		return
	}
	dial := l.dial.Load()
	ep, picked := selectEndpoint(healthy, dial.pref, l.localNode)
	if !picked {
		l.metrics.incTotal(l.service, "udp", "no_local_endpoint")
		return
	}
	target := net.JoinHostPort(ep.IP, strconv.Itoa(ep.TargetPortFor(dial.port)))
	upstream, err := net.Dial("udp", target)
	if err != nil {
		l.metrics.incTotal(l.service, "udp", "dial_failed")
		return
	}
	defer upstream.Close()
	stopCut := context.AfterFunc(l.cut, func() { _ = upstream.Close() })
	defer stopCut()
	if _, err := upstream.Write(payload); err != nil {
		l.metrics.incTotal(l.service, "udp", "write_failed")
		return
	}
	// Best-effort response read with a short deadline.
	_ = upstream.SetReadDeadline(time.Now().Add(2 * time.Second))
	respBuf := make([]byte, 64*1024)
	n, err := upstream.Read(respBuf)
	if err != nil {
		l.metrics.incTotal(l.service, "udp", "ok_no_reply")
		return
	}
	if _, werr := l.udp.WriteTo(respBuf[:n], from); werr != nil {
		l.metrics.incTotal(l.service, "udp", "reply_failed")
		return
	}
	l.metrics.incTotal(l.service, "udp", "ok")
}

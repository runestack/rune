// Package dataplane implements the per-node Rune data path (RUNE-041):
// per-VIP TCP/UDP userspace proxies, a kernel-side nftables reconciler
// (Linux only), an endpoint cache backed by the OrderedLog watch
// stream, and Prometheus metrics. The dataplane registers as an Agent
// Subsystem (internal/agent.Subsystem) so its lifecycle is governed by
// the agent.
//
// On startup the subsystem subscribes to the OrderedLog from seq 0,
// hydrates its endpoint cache, then transitions into live-watch mode.
// On watch disconnect it serves the last-known endpoint set for at
// most StaleBudget (default 30s) before failing closed (refusing new
// connections; existing connections continue until torn down).
//
// Listener lifecycle is driven by service registration. The agent's
// main wires a ServiceProvider that knows each service's VIP and port
// list. When a service is registered the subsystem opens TCP and UDP
// listeners on the VIP (or 127.0.0.1 in dev-mode) for each port; when
// it's unregistered listeners drain (TCP) or close (UDP) within
// DrainTimeout (default 30s). Dev-mode is signalled via Agent.Mode().
package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/endpoints"
	"github.com/runestack/rune/pkg/networking/localinstances"
	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/orderedlog"
	"github.com/runestack/rune/pkg/types"
)

// Defaults can be overridden via Config.
const (
	DefaultStaleBudget       = 30 * time.Second
	DefaultDrainTimeout      = 30 * time.Second
	DefaultReconnectMinDelay = 200 * time.Millisecond
	DefaultReconnectMaxDelay = 5 * time.Second
)

// Mode mirrors agent.Mode without importing it (avoids import cycle if
// the agent ever depends on the dataplane). Production is the
// kernel-DNAT-and-real-VIP path; Dev is the loopback-listener path
// used by laptop development on macOS.
type Mode int

const (
	ModeProduction Mode = iota
	ModeDev
)

func (m Mode) String() string {
	if m == ModeDev {
		return "dev"
	}
	return "production"
}

// ServiceProvider is the dataplane's read-only view of the service
// catalog. The dataplane needs each registered service's VIP + port
// list to open listeners; it doesn't care about everything else on
// the Service spec. The orchestrator wires the real provider in a
// follow-up; for now main.go uses an in-memory provider populated by
// the public Register / Unregister calls below.
type ServiceProvider interface {
	Lookup(serviceID string) (*types.Service, bool)
}

// NodeIDProvider returns the local node's stable identity. Used for
// localityPreference scoring (prefer-local, local-only).
type NodeIDProvider interface {
	NodeID() string
}

// staticNodeID is a tiny adapter for callers that already have a
// string identity.
type staticNodeID struct{ id string }

func (s staticNodeID) NodeID() string { return s.id }

// StaticNodeID wraps a string node ID into a NodeIDProvider.
func StaticNodeID(id string) NodeIDProvider { return staticNodeID{id: id} }

// Config bundles dataplane construction parameters.
type Config struct {
	// OrderedLog is the source of truth for endpoint mutations.
	// Required.
	OrderedLog orderedlog.OrderedLog

	// Services lets the dataplane look up VIP + ports for a service
	// referenced by an endpoints update. Optional; service registration
	// is driven by Store watch when set.
	Services ServiceProvider

	// Store watches service rows and opens per-VIP listeners. Required
	// for production cluster networking on single-node runed.
	Store store.Store

	// VIPResolver supplies cluster VIPs when a service row is missing
	// discovery.vip (legacy drift). Typically the VIP allocator.
	VIPResolver VIPResolver

	// Node identifies this node for localityPreference. Required for
	// "prefer-local" / "local-only" semantics; in its absence those
	// modes degrade to "no preference".
	Node NodeIDProvider

	// Mode is "production" (default) or "dev". Dev disables nftables
	// and listens on 127.0.0.1 instead of the real VIP.
	Mode Mode

	// ReservedHostPorts are the TCP ports the ingress listens on on every
	// address of this node, VIPs included (80 and 443 on an edge node).
	// The dataplane can't bind them, so the ingress passes it the VIPs'
	// connections through TakeConn.
	ReservedHostPorts []int

	// ServiceRange holds every VIP, including ones no service has now.
	// TakeConn keeps all of it away from the ingress.
	ServiceRange *net.IPNet

	// Logger; defaults to the global logger with component "dataplane".
	Logger log.Logger

	// StaleBudget is the time a watch disconnect can persist before
	// the proxy starts refusing new connections. Defaults to 30s.
	StaleBudget time.Duration

	// DrainTimeout is how long connections may go on when their listener is
	// closed. Defaults to 30s.
	DrainTimeout time.Duration
}

// Subsystem is the per-node dataplane. It implements the Subsystem
// interface used by internal/agent (Name / Start / Ready / Stop) but
// does not import the agent package directly to avoid cycles.
type Subsystem struct {
	cfg     Config
	log     log.Logger
	cache   *Cache
	proxy   *ProxyManager
	nfm     nftablesManager
	metrics *Metrics
	gauges  *serviceGauges

	// Network policy state (RUNE-064).
	policyMu sync.RWMutex
	policies map[string]*policy.Compiled
	// svcMeta maps serviceID -> the destination-side detail egress
	// evaluation needs: how egress rules address the service, and the
	// names its spec gives each port.
	svcMeta map[string]serviceMeta
	// serviceByName maps a namespace/name to the ID of the service that
	// holds it, so the egress path can find the *source* service's policy
	// from a LocalInstances identity, which carries name+namespace only.
	serviceByName map[types.NamespacedName]string
	// retired holds the deleted services whose policy still covers their
	// running instances. The value is whether the orchestrator has finished
	// its instance cleanup.
	retired        map[string]bool
	localInstances *policy.LocalInstancesTable
	outside        func(src net.IP) (bool, error) // see nodeNetworks

	mu      sync.Mutex
	started bool
	stopped bool
	readyCh chan struct{}
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	// last successful watch event timestamp; the staleness check uses
	// this to decide when to start failing closed.
	lastEventMu sync.RWMutex
	lastEvent   time.Time

	// Service VIP listener bookkeeping (production mode).
	vipHost       vipHost
	svcRegMu      sync.Mutex
	svcRegistered map[string]string // serviceID -> VIP
	svcWg         sync.WaitGroup
}

// New constructs a Subsystem. It registers the endpoints op types
// against cfg.OrderedLog (idempotent), but does not start any
// goroutines until Start is called.
func New(cfg Config) (*Subsystem, error) {
	if cfg.OrderedLog == nil {
		return nil, errors.New("dataplane: nil OrderedLog")
	}
	if cfg.Logger == nil {
		cfg.Logger = log.GetDefaultLogger().WithComponent("dataplane")
	} else {
		cfg.Logger = cfg.Logger.WithComponent("dataplane")
	}
	if cfg.StaleBudget <= 0 {
		cfg.StaleBudget = DefaultStaleBudget
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = DefaultDrainTimeout
	}
	if err := endpoints.Register(cfg.OrderedLog); err != nil {
		return nil, fmt.Errorf("dataplane: register endpoints op: %w", err)
	}
	if err := localinstances.Register(cfg.OrderedLog); err != nil {
		return nil, fmt.Errorf("dataplane: register local_instances op: %w", err)
	}
	nodeID := ""
	if cfg.Node != nil {
		nodeID = cfg.Node.NodeID()
	}
	m := newMetrics()
	cache := newCache()
	gauges := newServiceGauges(m, cache)
	s := &Subsystem{
		cfg:            cfg,
		log:            cfg.Logger,
		cache:          cache,
		metrics:        m,
		gauges:         gauges,
		nfm:            newNFTables(cfg.Mode, cfg.Logger),
		readyCh:        make(chan struct{}),
		policies:       make(map[string]*policy.Compiled),
		svcMeta:        make(map[string]serviceMeta),
		serviceByName:  make(map[types.NamespacedName]string),
		retired:        make(map[string]bool),
		localInstances: policy.NewLocalInstancesTable(nodeID),
		vipHost:        newLocalVIPHost(cfg.ServiceRange),
		svcRegistered:  make(map[string]string),
		outside:        newNodeNetworks().outside,
	}
	s.proxy = newProxyManager(cfg, cache, m, gauges, s.fresh, s.evaluatePolicy)
	return s, nil
}

// Name implements the agent.Subsystem interface.
func (s *Subsystem) Name() string { return "dataplane" }

// Ready returns a channel closed once the subsystem has hydrated its
// cache from the OrderedLog and is serving live updates.
func (s *Subsystem) Ready() <-chan struct{} { return s.readyCh }

// Cache returns the live endpoint cache. Exposed for diagnostics +
// tests; callers should not mutate the returned snapshot.
func (s *Subsystem) Cache() *Cache { return s.cache }

// IngressTarget chooses an instance of serviceID for one request the ingress
// received on the service's port, and returns its address. checkPolicy applies
// the service's network policy.
func (s *Subsystem) IngressTarget(serviceID string, port int, checkPolicy bool) (string, bool) {
	return s.proxy.ingressTarget(serviceID, port, checkPolicy)
}

// IngressTargetOther returns an address for another instance than the one in
// failed, an address from IngressTarget the ingress couldn't connect to.
func (s *Subsystem) IngressTargetOther(failed string) (string, bool) {
	return s.proxy.ingressTargetOther(failed)
}

// DialIngress connects the ingress to an address IngressTarget returned, or to
// any other address as it is.
func (s *Subsystem) DialIngress(ctx context.Context, addr string) (net.Conn, error) {
	return s.proxy.dialIngress(ctx, addr)
}

// Metrics returns the dataplane's Prometheus collector set so the
// agent's HTTP server can register them.
func (s *Subsystem) Metrics() *Metrics { return s.metrics }

// RegisterService opens listeners for svc on this node. Idempotent
// per service ID; mutating fields (port list, VIP) cause the
// listener set to be reconciled. Safe to call before Start.
func (s *Subsystem) RegisterService(svc *types.Service) error {
	if svc == nil {
		return errors.New("dataplane: nil service")
	}
	// Compile and store policy before opening listeners so the very
	// first connection sees the active rule set.
	s.syncPolicy(svc)
	return s.proxy.Register(svc)
}

// syncPolicy compiles svc's network policy and refreshes the policy
// indexes without touching listeners.
//
// It is split out of RegisterService because policy must be tracked
// for every service this node knows about, not just the ones that get
// a VIP listener: a port-less service (a worker with no inbound ports)
// never reaches RegisterService, but can still be the *source* of
// egress-policied traffic that evaluatePolicy has to resolve.
func (s *Subsystem) syncPolicy(svc *types.Service) {
	if svc == nil || svc.ID == "" {
		return
	}
	compiled := policy.Compile(svc)
	meta := metaOf(svc)
	rules := 0
	if compiled != nil {
		rules = compiled.IngressRuleCount() + compiled.EgressRuleCount()
	}

	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	// A rename frees the old namespace/name slot.
	if prev, ok := s.svcMeta[svc.ID]; ok && prev.ident != meta.ident {
		s.freeNameLocked(svc.ID)
	}
	// A retired service waits for its name to have no instances, which a
	// replacement's own instances would prevent.
	if holder := s.serviceByName[meta.ident]; holder != svc.ID {
		if _, retired := s.retired[holder]; retired {
			s.dropPolicyLocked(holder)
		}
	}
	delete(s.retired, svc.ID) // a rollback can undo a delete
	s.serviceByName[meta.ident] = svc.ID
	s.svcMeta[svc.ID] = meta
	if compiled == nil {
		delete(s.policies, svc.ID)
	} else {
		s.policies[svc.ID] = compiled
	}
	s.gauges.register(svc.ID, meta.ident, rules)
}

// TakeConn takes over a connection the ingress accepted if it was made to a
// service address, and reports whether it did. If no service listens there, it
// closes the connection: a retired VIP must not serve the ingress's routes.
func (s *Subsystem) TakeConn(conn net.Conn) bool {
	if s.proxy.handoffs.deliver(conn) {
		return true
	}
	if s.cfg.ServiceRange == nil || !s.cfg.ServiceRange.Contains(remoteIP(conn.LocalAddr())) {
		return false
	}
	_ = conn.Close()
	return true
}

// UnregisterService closes listeners for serviceID. Connections drain
// in the background for up to DrainTimeout. Idempotent.
//
// It deliberately does NOT drop policy state. This is also called
// mid-reconcile when a service's VIP changes, and dropping the
// service's egress rules there would leave its *running* instances
// unpoliced across two netlink round-trips and a socket rebind.
// Policy outlives the listeners when the service is deleted too — see
// retirePolicy.
func (s *Subsystem) UnregisterService(serviceID string) {
	s.proxy.Unregister(serviceID, func() {})
}

// retirePolicy keeps a deleted service's policy until its instances are
// gone: they run through the drain window, and can still dial out.
//
// Gone means both that the orchestrator finished its instance cleanup and
// that LocalInstances lists none. Cleanup also finishes when a container
// fails to stop, and the table can briefly miss a running container.
func (s *Subsystem) retirePolicy(svc *types.Service) {
	if svc == nil || svc.ID == "" {
		return
	}
	cleaned := svc.Metadata == nil || !slices.Contains(svc.Metadata.Finalizers, types.FinalizerTypeInstanceCleanup)
	ident := metaOf(svc).ident

	s.policyMu.RLock()
	holder, held := s.serviceByName[ident]
	s.policyMu.RUnlock()
	if held && holder != svc.ID { // replaced
		s.dropPolicy(svc.ID)
		return
	}

	s.syncPolicy(svc) // not known yet if the agent started mid-teardown
	s.policyMu.Lock()
	s.retired[svc.ID] = cleaned
	s.policyMu.Unlock()
	s.releaseRetiredPolicies()
}

// releaseRetiredPolicies drops the policy of every retired service whose
// instances are gone.
func (s *Subsystem) releaseRetiredPolicies() {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	for id, cleaned := range s.retired {
		if cleaned && !s.localInstances.HasService(s.svcMeta[id].ident) {
			s.dropPolicyLocked(id)
		}
	}
}

// dropPolicy removes all policy state for serviceID, and its gauges.
func (s *Subsystem) dropPolicy(serviceID string) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.dropPolicyLocked(serviceID)
}

func (s *Subsystem) dropPolicyLocked(serviceID string) {
	s.freeNameLocked(serviceID)
	delete(s.svcMeta, serviceID)
	delete(s.policies, serviceID)
	delete(s.retired, serviceID)
	s.gauges.release(serviceID)
}

// freeNameLocked gives up serviceID's name, unless another service has
// taken it.
func (s *Subsystem) freeNameLocked(serviceID string) {
	if ident := s.svcMeta[serviceID].ident; s.serviceByName[ident] == serviceID {
		delete(s.serviceByName, ident)
	}
}

// LocalInstances returns the agent's IP -> identity table for
// diagnostics and tests.
func (s *Subsystem) LocalInstances() *policy.LocalInstancesTable { return s.localInstances }

// serviceMeta is the destination-side detail egress evaluation needs
// about a service.
type serviceMeta struct {
	// ident is how policy rules address the service.
	ident types.NamespacedName
	// portNames maps a service port to the names its spec gives it,
	// so an egress rule written `ports: [postgres]` resolves against
	// the destination's own port list.
	portNames map[int][]string
}

// metaOf derives the destination-side detail from a service spec.
// Name falls back to the service ID for legacy specs that never set
// Name.
func metaOf(svc *types.Service) serviceMeta {
	name := svc.Name
	if name == "" {
		name = svc.ID
	}
	m := serviceMeta{ident: types.NamespacedName{Namespace: svc.Namespace, Name: name}}
	for _, p := range svc.Ports {
		if p.Name == "" || p.Port <= 0 {
			continue
		}
		if m.portNames == nil {
			m.portNames = make(map[int][]string, len(svc.Ports))
		}
		m.portNames[p.Port] = append(m.portNames[p.Port], p.Name)
	}
	return m
}

// sourcePolicy returns the policy of the service a local container belongs
// to. exists is false if there is no such service: a container that failed to
// stop can outlive its service, and has no policy left to hold it back.
func (s *Subsystem) sourcePolicy(src types.NamespacedName) (compiled *policy.Compiled, exists bool) {
	s.policyMu.RLock()
	id, known := s.serviceByName[src]
	compiled = s.policies[id]
	s.policyMu.RUnlock()
	// Containers from before these labels existed can't be matched.
	if known || s.cfg.Store == nil || src.Namespace == "" || src.Name == "" {
		return compiled, true
	}
	// A service can be new enough that its event hasn't arrived yet.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var svc types.Service
	if err := s.cfg.Store.Get(ctx, types.ResourceTypeService, src.Namespace, src.Name, &svc); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("Failed to look up the service a connection came from; refusing the connection",
				log.Str("namespace", src.Namespace), log.Str("service", src.Name), log.Err(err))
		}
		return nil, false
	}
	return policy.Compile(&svc), true
}

// evaluatePolicy is the closure handed to the proxy manager. It
// resolves the source IP to identity via the LocalInstances table,
// checks the *source* service's egress policy against the dial target
// (RUNE-064: egress is evaluated when a local instance dials a service
// VIP), then evaluates the destination service's ingress policy.
//
// Egress coverage is deliberately scoped to what the VIP proxy can
// see: dials from same-node instances to service VIPs. Traffic that
// never crosses the proxy (direct container-IP or internet dials) is
// out of reach here and needs the kernel-side nftables path — see
// https://github.com/runestack/rune/issues/194.
func (s *Subsystem) evaluatePolicy(serviceID string, srcIP, dstIP net.IP, port int, proto string) policy.Result {
	peer := s.localInstances.PeerInfoFor(srcIP)
	s.policyMu.RLock()
	dstPolicy := s.policies[serviceID]
	dst := s.svcMeta[serviceID]
	s.policyMu.RUnlock()
	var srcPolicy *policy.Compiled
	if peer.SameNode && peer.Identity != nil {
		src := types.NamespacedName{Namespace: peer.Identity.Namespace, Name: peer.Identity.Service}
		var exists bool
		if srcPolicy, exists = s.sourcePolicy(src); !exists {
			return policy.Result{
				Decision:    policy.DecisionDeny,
				Reason:      policy.ReasonDeniedSourceGone,
				MatchedRule: -1,
				Direction:   policy.DirectionEgress,
				PolicyOwner: src,
			}
		}
	}

	if peer.Identity == nil || !peer.SameNode {
		// No identity means no egress rules are applied at all — this
		// path fails open by design (the ingress controller and
		// host-originated dials legitimately have no instance
		// identity). Count it, so "identity resolution broke and
		// egress silently stopped enforcing" is a visible rise rather
		// than an absence of denials. See #197.
		s.metrics.incPolicySrcUnknown(dst.ident)
	}

	if srcPolicy.HasEgressRules() {
		res := srcPolicy.EvaluateEgress(policy.EgressTarget{
			Service:   dst.ident.Name,
			Namespace: dst.ident.Namespace,
			Port:      port,
			PortNames: dst.portNames[port],
			IP:        dstIP,
		}, proto)
		if res.Decision == policy.DecisionDeny {
			return res
		}
		// Report the egress allow when the destination has no ingress
		// policy of its own; otherwise EvaluateIngress returns
		// DecisionNoPolicy and the allow counter never sees an egress
		// decision at all.
		if res.Decision == policy.DecisionAllow && !dstPolicy.HasIngressRules() {
			return res
		}
	}
	res := dstPolicy.EvaluateIngress(peer, port, proto)
	if res.Decision != policy.DecisionNoPolicy || peer.Identity != nil {
		return res
	}
	// A service takes callers on other machines only if its policy says so:
	// anyone on the node's network can send packets for a service address to
	// the node.
	denied := policy.Result{Decision: policy.DecisionDeny, MatchedRule: -1, Direction: policy.DirectionIngress}
	outside, err := s.outside(srcIP)
	switch {
	case err != nil:
		denied.Reason, denied.Err = policy.ReasonDeniedOriginUnknown, err
	case outside:
		denied.Reason = policy.ReasonDeniedOutsideNode
	default:
		return res
	}
	return denied
}

// PolicyFor returns the compiled policy for serviceID for diagnostics.
func (s *Subsystem) PolicyFor(serviceID string) *policy.Compiled {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	return s.policies[serviceID]
}

// Start begins the watch loop and reconciler. Returns once Ready
// becomes ready or the context is cancelled.
func (s *Subsystem) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("dataplane: already started")
	}
	s.started = true
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.mu.Unlock()

	// Hydrate cache from a snapshot before going live so the watch
	// loop can resume from a known seq without missing events.
	startSeq, err := s.hydrate(ctx)
	if err != nil {
		return fmt.Errorf("dataplane: hydrate: %w", err)
	}
	s.markFresh()

	close(s.readyCh)

	// Before any VIP is on the node: containers may be dialing them already.
	if s.cfg.Mode != ModeDev {
		if err := s.vipHost.holdRange(); err != nil {
			s.log.Error("Failed to keep connections to service addresses on this node; network policy can miss containers that dial while runed is down", log.Err(err))
		}
	}

	if s.cfg.Store != nil {
		// Watch before listing. A teardown that finished in between would
		// otherwise leave its service's policy registered for good.
		watchCh, werr := s.cfg.Store.Watch(runCtx, types.ResourceTypeService, "")
		if werr != nil {
			return fmt.Errorf("dataplane: service watch: %w", werr)
		}
		if err := s.reconcileServicesFromStore(ctx); err != nil {
			s.log.Warn("Dataplane initial service reconcile had errors", log.Err(err))
		}
		s.svcWg.Add(1)
		go s.runServiceWatch(runCtx, watchCh)
	}

	s.wg.Add(1)
	go s.watchLoop(runCtx, startSeq)

	s.log.Info("dataplane started",
		log.Str("mode", s.cfg.Mode.String()),
		log.F("from_seq", startSeq),
		log.Duration("stale_budget", s.cfg.StaleBudget),
	)
	return nil
}

// Stop drains all listeners and shuts down the watch loop. Honors
// ctx for an upper bound on drain time.
func (s *Subsystem) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	cancel := s.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.proxy.Shutdown(ctx)
	s.nfm.Close()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		s.svcWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	// Last, because the connections being drained need their VIP to finish,
	// and a service event still being handled can add one.
	s.teardownServiceVIPs()
	s.log.Info("dataplane stopped")
	return nil
}

// hydrate reads a snapshot, populates the cache for every endpoints/
// key, and returns the seq from which the watch loop should resume.
func (s *Subsystem) hydrate(ctx context.Context) (uint64, error) {
	snap, seq, err := s.cfg.OrderedLog.Snapshot(ctx)
	if err != nil {
		return 0, err
	}
	defer snap.Close()
	const endpointsPrefix = "endpoints/"
	recorded := map[string]bool{}
	if err := snap.Range([]byte(endpointsPrefix), func(key, value []byte) error {
		recorded[strings.TrimPrefix(string(key), endpointsPrefix)] = true
		var se types.ServiceEndpoints
		if err := decodePayload(value, &se); err != nil {
			s.log.Warn("hydrate: skip malformed endpoints record", log.Err(err))
			return nil
		}
		s.cache.Set(se.ServiceID, se.Endpoints)
		s.endpointsChanged(se.ServiceID)
		return nil
	}); err != nil {
		return 0, err
	}
	// Their delete events may be among those pruned from the log.
	for _, cached := range s.cache.Snapshot() {
		if !recorded[cached.ServiceID] {
			s.cache.Delete(cached.ServiceID)
			s.endpointsChanged(cached.ServiceID)
		}
	}
	if err := snap.Range([]byte("local_instances/"), func(_, value []byte) error {
		var li types.LocalInstances
		if err := decodeJSON(value, &li); err != nil {
			s.log.Warn("hydrate: skip malformed local_instances record", log.Err(err))
			return nil
		}
		n := s.localInstances.Apply(li)
		s.metrics.setLocalInstances(n)
		return nil
	}); err != nil {
		return 0, err
	}
	return seq, nil
}

// watchLoop subscribes to OrderedLog from startSeq+1 (live) and
// updates the cache. On disconnect it reconnects with backoff and
// will issue a fresh hydrate on ErrCompacted.
func (s *Subsystem) watchLoop(ctx context.Context, fromSeq uint64) {
	defer s.wg.Done()
	delay := s.cfg.reconnectDelay()
	cur := fromSeq
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		ch, err := s.cfg.OrderedLog.Watch(ctx, cur)
		if errors.Is(err, orderedlog.ErrCompacted) {
			s.log.Warn("watch: compacted, re-hydrating")
			newSeq, herr := s.hydrate(ctx)
			if herr != nil {
				s.log.Error("watch: re-hydrate failed", log.Err(herr))
				s.staleSleep(ctx, delay.next())
				continue
			}
			cur = newSeq
			s.markFresh()
			continue
		}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			s.log.Warn("watch: subscribe failed", log.Err(err))
			s.staleSleep(ctx, delay.next())
			continue
		}
		delay.reset()
		// The subscription is live; mark fresh immediately so there
		// is no stale gap before consume's first heartbeat tick.
		s.markFresh()
		stop := s.consume(ctx, ch, &cur)
		if stop {
			return
		}
		// Channel closed (server-side drop). Loop and reconnect.
	}
}

// consume drains ch, applying mutations to the cache and updating
// the freshness clock. Returns true when ctx is done.
//
// A heartbeat ticker refreshes the freshness clock even when no
// events arrive. A connected-but-idle watch — a quiet cluster with no
// endpoint or instance changes for a while — is still perfectly
// healthy, and the proxy must not fail closed just because nothing
// has changed recently. Only a real watch disconnect should age the
// freshness clock out: that closes ch (or errors the subscribe),
// ends this function, and drops watchLoop into staleSleep backoff
// where markFresh is deliberately NOT called — so fresh() correctly
// trips false past StaleBudget there.
func (s *Subsystem) consume(ctx context.Context, ch <-chan orderedlog.Event, cur *uint64) bool {
	heartbeat := s.cfg.StaleBudget / 3
	if heartbeat <= 0 {
		heartbeat = DefaultStaleBudget / 3
	}
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-tick.C:
			// ch still open => the watch is connected and healthy
			// even if idle. Keep the dataplane fresh.
			s.markFresh()
		case ev, ok := <-ch:
			if !ok {
				return false
			}
			s.applyEvent(ev)
			*cur = ev.Seq
			s.markFresh()
		}
	}
}

func (s *Subsystem) applyEvent(ev orderedlog.Event) {
	for _, m := range ev.Mutations {
		switch {
		case endpoints.IsEndpointsMutation(m):
			s.applyEndpointsMutation(m)
		case localinstances.IsLocalInstancesMutation(m):
			s.applyLocalInstancesMutation(m)
		}
	}
}

func (s *Subsystem) applyEndpointsMutation(m orderedlog.Mutation) {
	switch m.Kind {
	case orderedlog.MutationDelete:
		s.cache.Delete(m.Name)
		s.endpointsChanged(m.Name)
		s.log.Debug("endpoints deleted", log.Str("service_id", m.Name))
	case orderedlog.MutationPut:
		se, err := endpoints.DecodePayload(m)
		if err != nil {
			s.log.Warn("apply: decode endpoints payload failed", log.Err(err))
			return
		}
		s.cache.Set(se.ServiceID, se.Endpoints)
		s.endpointsChanged(se.ServiceID)
		s.log.Debug("endpoints updated",
			log.Str("service_id", se.ServiceID),
			log.Int("count", len(se.Endpoints)),
		)
	}
}

// endpointsChanged has to be called after each change to the cache.
func (s *Subsystem) endpointsChanged(serviceID string) {
	s.gauges.endpointsChanged(serviceID)
	s.proxy.withdrawals.endpointsChanged(serviceID)
}

func (s *Subsystem) applyLocalInstancesMutation(m orderedlog.Mutation) {
	switch m.Kind {
	case orderedlog.MutationDelete:
		n := s.localInstances.Remove(m.Name)
		s.metrics.setLocalInstances(n)
		s.log.Debug("local_instances deleted", log.Str("node_id", m.Name))
	case orderedlog.MutationPut:
		li, err := localinstances.DecodePayload(m)
		if err != nil {
			s.log.Warn("apply: decode local_instances payload failed", log.Err(err))
			return
		}
		n := s.localInstances.Apply(li)
		s.metrics.setLocalInstances(n)
		s.log.Debug("local_instances updated",
			log.Str("node_id", li.NodeID),
			log.Int("count", len(li.Instances)),
		)
	}
	s.releaseRetiredPolicies()
}

// fresh reports whether the dataplane has received a watch event
// (or finished hydration) within StaleBudget. Used by the proxy to
// fail closed on extended watch disconnects.
func (s *Subsystem) fresh() bool {
	s.lastEventMu.RLock()
	defer s.lastEventMu.RUnlock()
	if s.lastEvent.IsZero() {
		return false
	}
	return time.Since(s.lastEvent) <= s.cfg.StaleBudget
}

func (s *Subsystem) markFresh() {
	now := time.Now()
	s.lastEventMu.Lock()
	s.lastEvent = now
	s.lastEventMu.Unlock()
	s.metrics.setWatchLag(0)
}

// staleSleep waits d while watching ctx and updating the watch-lag
// metric so operators can see the disconnect.
func (s *Subsystem) staleSleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			return
		case <-tick.C:
			s.lastEventMu.RLock()
			last := s.lastEvent
			s.lastEventMu.RUnlock()
			if !last.IsZero() {
				s.metrics.setWatchLag(time.Since(last).Seconds())
			}
		}
	}
}

// reconnectDelay returns an exponential backoff helper.
func (c Config) reconnectDelay() *backoff {
	min := DefaultReconnectMinDelay
	max := DefaultReconnectMaxDelay
	return &backoff{cur: min, min: min, max: max}
}

type backoff struct {
	cur, min, max time.Duration
}

func (b *backoff) next() time.Duration {
	d := b.cur
	b.cur *= 2
	if b.cur > b.max {
		b.cur = b.max
	}
	return d
}
func (b *backoff) reset() { b.cur = b.min }

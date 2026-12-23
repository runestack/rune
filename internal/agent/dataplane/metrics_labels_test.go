package dataplane

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/runestack/rune/pkg/networking/endpoints"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// scrape returns dp's metrics as /metrics serves them: series -> value.
func scrape(t *testing.T, dp *Subsystem) map[string]string {
	t.Helper()
	reg := prometheus.NewRegistry()
	if err := dp.Metrics().Register(reg); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	out := map[string]string{}
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if i := strings.LastIndex(line, " "); i > 0 && !strings.HasPrefix(line, "#") {
			out[line[:i]] = line[i+1:]
		}
	}
	return out
}

func wantSeries(t *testing.T, got map[string]string, series, value string) {
	t.Helper()
	if v, ok := got[series]; !ok || v != value {
		t.Errorf("%s = %q (present %v), want %s", series, v, ok, value)
	}
}

// Labels are sorted by name in the text format.
const (
	apiRules     = `rune_policy_rules{namespace="prod",service="api"}`
	apiLastSeq   = `rune_policy_last_seq{namespace="prod",service="api"}`
	apiEndpoints = `rune_proxy_endpoint_health{namespace="prod",service="api"}`
	apiListeners = `rune_proxy_listeners_open{namespace="prod",protocol="tcp",service="api"}`
	apiActive    = `rune_proxy_connections_active{namespace="prod",protocol="tcp",service="api"}`
	apiTotalOK   = `rune_proxy_connections_total{namespace="prod",protocol="tcp",result="ok",service="api"}`
)

// wantNoAPIGauges checks that every gauge deleted with the service is gone.
func wantNoAPIGauges(t *testing.T, got map[string]string) {
	t.Helper()
	for _, s := range []string{apiRules, apiLastSeq, apiEndpoints, apiListeners} {
		if v, ok := got[s]; ok {
			t.Errorf("%s = %s, want no series", s, v)
		}
	}
	for s := range got {
		if strings.Contains(s, `service=""`) {
			t.Errorf("series for an unknown service: %s", s)
		}
	}
}

func metricsService(id, name, ns string, port, target int, allow string) *types.Service {
	return &types.Service{
		ID: id, Name: name, Namespace: ns,
		Ports:     []types.ServicePort{{Name: "tcp", Port: port, TargetPort: target, Protocol: "tcp"}},
		Discovery: &types.ServiceDiscovery{VIP: "ignored-in-dev"},
		NetworkPolicy: &types.ServiceNetworkPolicy{
			Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{CIDR: allow}}}},
		},
	}
}

func dialPort(t *testing.T, port int) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", itoa(port)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// roundTrip sends one message through the proxy and waits for the close.
func roundTrip(t *testing.T, port int) {
	t.Helper()
	conn := dialPort(t, port)
	_, _ = conn.Write([]byte("hi"))
	_ = conn.(*net.TCPConn).CloseWrite()
	_, _ = io.ReadAll(conn)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestMetrics_ServiceIsTheNameAndCarriesTheNamespace(t *testing.T) {
	echo := startEcho(t)
	dp := startDataplane(t)

	// The same name in two namespaces: one allows the dial, one denies it.
	prod, dev := mustFreePort(t), mustFreePort(t)
	for _, svc := range []*types.Service{
		metricsService("id-prod", "api", "prod", prod, echo.Port, "127.0.0.0/8"),
		metricsService("id-dev", "api", "dev", dev, echo.Port, "10.0.0.0/24"),
	} {
		if err := dp.RegisterService(svc); err != nil {
			t.Fatal(err)
		}
		publishEndpoint(t, dp, svc.ID, "127.0.0.1", echo.Port)
		waitForCache(dp, svc.ID, 1, 2*time.Second)
	}
	roundTrip(t, prod)
	roundTrip(t, dev)
	eventually(t, "both connections to finish", func() bool {
		got := scrape(t, dp)
		return got[apiActive] == "0" && got[strings.Replace(apiActive, "prod", "dev", 1)] == "0"
	})

	got := scrape(t, dp)
	for _, ns := range []string{"prod", "dev"} {
		for _, s := range []string{apiRules, apiEndpoints, apiListeners} {
			wantSeries(t, got, strings.Replace(s, "prod", ns, 1), "1")
		}
		wantSeries(t, got, `rune_policy_source_unidentified_total{namespace="`+ns+`",service="api"}`, "1")
	}
	wantSeries(t, got, apiTotalOK, "1")
	wantSeries(t, got, `rune_policy_allows_total{namespace="prod",policy="api",service="api"}`, "1")
	wantSeries(t, got, `rune_proxy_connections_total{namespace="dev",protocol="tcp",result="policy_denied",service="api"}`, "1")
	wantSeries(t, got, `rune_policy_drops_total{direction="ingress",namespace="dev",policy="api",reason="no_matching_rule",service="api"}`, "1")

	// Nothing carries an ID, and service never appears without namespace.
	withService := map[string]bool{}
	for s := range got {
		if strings.Contains(s, "id-") {
			t.Errorf("series carries a service ID: %s", s)
		}
		if regexp.MustCompile(`[{,]service="`).MatchString(s) {
			withService[s[:strings.Index(s, "{")]] = true
			if !strings.Contains(s, `namespace="`) {
				t.Errorf("series has service but no namespace: %s", s)
			}
		}
	}
	if len(withService) != 9 {
		t.Errorf("checked %d metrics with a service label, want 9: %v", len(withService), withService)
	}
}

// Endpoints hydrate from the log before services are known, so their count
// waits for the service to register.
func TestMetrics_EndpointsRecordedBeforeTheService(t *testing.T) {
	dp := startDataplane(t)
	publishEndpoint(t, dp, "id-a", "127.0.0.1", 1234)
	waitForCache(dp, "id-a", 1, 2*time.Second)
	wantNoAPIGauges(t, scrape(t, dp))

	if err := dp.RegisterService(metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")); err != nil {
		t.Fatal(err)
	}
	wantSeries(t, scrape(t, dp), apiEndpoints, "1")
}

// Dropping a port, or closing the listeners to rebuild them, is counted.
func TestMetrics_ClosedListenersAreCounted(t *testing.T) {
	dp := startDataplane(t)
	svc := metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	onePort := *svc
	svc.Ports = append(svc.Ports, types.ServicePort{Name: "admin", Port: mustFreePort(t), Protocol: "tcp"})
	for _, step := range []struct {
		svc  *types.Service
		want string
	}{{svc, "2"}, {&onePort, "1"}} {
		if err := dp.RegisterService(step.svc); err != nil {
			t.Fatal(err)
		}
		wantSeries(t, scrape(t, dp), apiListeners, step.want)
	}
	dp.UnregisterService("id-a")
	wantSeries(t, scrape(t, dp), apiListeners, "0")
}

// A service recreated under its old name registers before the old one's
// endpoint delete arrives. That delete must not touch the new gauges.
func TestMetrics_LateEventsOfAReplacedServiceAreIgnored(t *testing.T) {
	dp := startDataplane(t)
	publishEndpoint(t, dp, "id-old", "127.0.0.1", 1234)
	waitForCache(dp, "id-old", 1, 2*time.Second)
	old := metricsService("id-old", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	old.Ports = append(old.Ports, types.ServicePort{Name: "dns", Port: mustFreePort(t), Protocol: "udp"})
	if err := dp.RegisterService(old); err != nil {
		t.Fatal(err)
	}

	recreated := metricsService("id-new", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	recreated.NetworkPolicy.Ingress = append(recreated.NetworkPolicy.Ingress, recreated.NetworkPolicy.Ingress[0])
	publishEndpoint(t, dp, "id-new", "127.0.0.1", 1234)
	waitForCache(dp, "id-new", 1, 2*time.Second)
	if err := dp.RegisterService(recreated); err != nil {
		t.Fatal(err)
	}

	check := func(when string) {
		t.Helper()
		got := scrape(t, dp)
		wantSeries(t, got, apiEndpoints, "1")
		wantSeries(t, got, apiListeners, "1")
		wantSeries(t, got, apiRules, "2")
		if _, ok := got[strings.Replace(apiListeners, "tcp", "udp", 1)]; ok {
			t.Errorf("%s: the old service's udp listener is reported for the new one", when)
		}
	}
	check("after the new one registers")

	if err := endpoints.NewPublisher(dp.cfg.OrderedLog).Delete(context.Background(), "id-old"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the old endpoints to go", func() bool { _, ok := dp.cache.Get("id-old"); return !ok })
	dp.UnregisterService("id-old")
	dp.dropPolicy("id-old")
	check("after the old one's last events")

	dp.UnregisterService("id-new")
	dp.dropPolicy("id-new")
	publishEndpoint(t, dp, "id-new", "127.0.0.1", 1234)
	publishEndpoint(t, dp, "id-sync", "127.0.0.1", 1234)
	waitForCache(dp, "id-sync", 1, 2*time.Second) // so id-new's write was applied
	wantNoAPIGauges(t, scrape(t, dp))
}

// A connection still draining when its service is deleted and recreated
// decrements the gauge the new service shares. It ends at 0, is never
// negative, and its close brings no deleted series back.
func TestMetrics_ConnectionDrainingAcrossARecreate(t *testing.T) {
	for _, recreate := range []bool{true, false} {
		echo := startEcho(t)
		dp := startDataplane(t)
		start := func(id string) net.Conn {
			t.Helper()
			port := mustFreePort(t)
			publishEndpoint(t, dp, id, "127.0.0.1", echo.Port)
			waitForCache(dp, id, 1, 2*time.Second)
			dp.handleServiceWatchEvent(context.Background(), store.WatchEvent{
				Type: store.WatchEventCreated, Resource: metricsService(id, "api", "prod", port, echo.Port, "127.0.0.0/8"),
			})
			conn := dialPort(t, port)
			_, _ = conn.Write([]byte("x"))
			if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
				t.Fatalf("connection not proxied: %v", err)
			}
			return conn
		}
		draining := start("id-old")
		wantSeries(t, scrape(t, dp), apiActive, "1")

		tombstone := metricsService("id-old", "api", "prod", 0, 0, "127.0.0.0/8")
		tombstone.Status = types.ServiceStatusDeleted
		dp.handleServiceWatchEvent(context.Background(), store.WatchEvent{Type: store.WatchEventUpdated, Resource: tombstone})
		got := scrape(t, dp)
		wantSeries(t, got, apiActive, "1")
		wantSeries(t, got, apiTotalOK, "1") // counters outlive the service
		wantNoAPIGauges(t, got)

		wantEnd := "1"
		if recreate {
			fresh := start("id-new")
			wantSeries(t, scrape(t, dp), apiActive, "2")
			_ = fresh.Close()
			wantEnd = "2"
		}
		_ = draining.Close()
		eventually(t, "active connections to reach 0", func() bool {
			v := scrape(t, dp)[apiActive]
			if strings.HasPrefix(v, "-") {
				t.Fatalf("active connections went negative: %s", v)
			}
			return v == "0"
		})
		got = scrape(t, dp)
		wantSeries(t, got, apiTotalOK, wantEnd) // the counter carries on across the recreate
		if recreate {
			wantSeries(t, got, apiListeners, "1")
			wantSeries(t, got, apiEndpoints, "1")
		} else {
			wantNoAPIGauges(t, got)
		}
	}
}

// Service and endpoint events come from separate goroutines. Whatever the
// interleaving, the gauges settle on the current service.
func TestMetrics_ConcurrentRecreateAndEndpointEvents(t *testing.T) {
	dp := startDataplane(t)
	const rounds = 30
	last := "id-" + itoa(rounds)
	if err := dp.RegisterService(metricsService("id-0", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= rounds; i++ {
			prev := "id-" + itoa(i-1)
			dp.UnregisterService(prev)
			dp.dropPolicy(prev)
			_ = dp.RegisterService(metricsService("id-"+itoa(i), "api", "prod", 0, 1234, "127.0.0.0/8"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 1; i <= rounds; i++ {
			id, prev := "id-"+itoa(i), "id-"+itoa(i-1)
			dp.cache.Set(id, []types.Endpoint{{IP: "127.0.0.1"}, {IP: "127.0.0.2"}})
			dp.gauges.endpointsChanged(id)
			dp.cache.Delete(prev)
			dp.gauges.endpointsChanged(prev)
		}
	}()
	wg.Wait()
	wantSeries(t, scrape(t, dp), apiEndpoints, "2")
	dp.UnregisterService(last)
	dp.dropPolicy(last)
	wantNoAPIGauges(t, scrape(t, dp))
}

// A deleted service with no instances left when runed starts gets no
// listeners, policy or gauges: nothing would remove them once its record is
// deleted.
func TestServiceReconcile_SkipsTombstonesAtBoot(t *testing.T) {
	st := store.NewTestStore()
	live := metricsService("id-live", "web", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	tombstone := metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	tombstone.Status = types.ServiceStatusDeleted
	for _, svc := range []*types.Service{live, tombstone} {
		if err := st.Create(context.Background(), types.ResourceTypeService, svc.Namespace, svc.Name, svc); err != nil {
			t.Fatal(err)
		}
	}
	dp := startDataplaneWithStore(t, st)

	if got := openListeners(dp); got["id-a"] != 0 || got["id-live"] != 1 {
		t.Errorf("listeners by service = %v, want only id-live", got)
	}
	if dp.PolicyFor("id-a") != nil {
		t.Error("the tombstone's policy was registered")
	}
	if dp.PolicyFor("id-live") == nil {
		t.Error("the live service's policy was not registered")
	}
	wantNoAPIGauges(t, scrape(t, dp))
}

// The store emits after it commits, so a recreated service's Created event
// can arrive before the old record's Deleted. The live service keeps its
// listeners, its policy and its gauges.
func TestServiceDeleteEvent_AfterTheRecreateIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name, newID string
		untyped     bool // as the Badger store emits it
	}{
		{"same ID, untyped", "id-old", true}, // a rollback restores the old ID
		{"new ID, untyped", "id-new", true},
		{"same ID, typed", "id-old", false},
		{"new ID, typed", "id-new", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dp := startDataplane(t)
			old := metricsService("id-old", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
			live := metricsService(tc.newID, "api", "prod", old.Ports[0].Port, 1234, "127.0.0.0/8")
			if tc.newID != old.ID {
				live.Ports[0].Port = mustFreePort(t)
				// The old service can still be registered if its teardown
				// finished before the watch began.
				if err := dp.registerServiceDataplane(old); err != nil {
					t.Fatal(err)
				}
			}
			var record interface{} = old
			if tc.untyped {
				record = untypedRecord(t, old)
			}
			ctx := context.Background()
			dp.handleServiceWatchEvent(ctx, store.WatchEvent{Type: store.WatchEventCreated, Resource: live})
			dp.handleServiceWatchEvent(ctx, store.WatchEvent{Type: store.WatchEventDeleted, Resource: record})

			if n := openListeners(dp)[live.ID]; n != 1 {
				t.Errorf("live service has %d listeners, want 1", n)
			}
			policy := dp.PolicyFor(live.ID)
			if policy == nil {
				t.Fatal("live service lost its policy")
			}
			// Egress rules are looked up by name.
			if dp.serviceByName[types.NamespacedName{Namespace: "prod", Name: "api"}] != live.ID {
				t.Error("live service's policy is no longer found by name")
			}
			got := scrape(t, dp)
			wantSeries(t, got, apiRules, "1")
			wantSeries(t, got, apiListeners, "1")
		})
	}
}

// Removing a service's last port closes its listener but keeps its policy,
// which still applies to connections it makes. Adding the port back reopens
// the listener.
func TestServiceReconcile_RemovingEveryPortClosesItsListeners(t *testing.T) {
	dp := startDataplane(t)
	svc := metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	update := func(ports []types.ServicePort) {
		next := *svc
		next.Ports = ports
		dp.handleServiceWatchEvent(context.Background(), store.WatchEvent{Type: store.WatchEventUpdated, Resource: &next})
	}
	addr := net.JoinHostPort("127.0.0.1", itoa(svc.Ports[0].Port))

	update(svc.Ports)
	_ = dialPort(t, svc.Ports[0].Port)

	update(nil)
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = conn.Close()
		t.Error("the removed port still accepts connections")
	}
	if _, ok := dp.svcRegistered["id-a"]; ok {
		t.Error("the service still holds its VIP on this node")
	}
	if dp.PolicyFor("id-a") == nil {
		t.Error("the service lost its policy")
	}
	wantSeries(t, scrape(t, dp), apiListeners, "0")

	update(svc.Ports)
	_ = dialPort(t, svc.Ports[0].Port)
	wantSeries(t, scrape(t, dp), apiListeners, "1")
}

// fakeVIPHost counts each VIP's users, like the real one.
type fakeVIPHost struct {
	mu   sync.Mutex
	refs map[string]int
}

func (h *fakeVIPHost) holdRange() error    { return nil }
func (h *fakeVIPHost) add(ip net.IP) error { h.count(ip, 1); return nil }
func (h *fakeVIPHost) remove(ip net.IP)    { h.count(ip, -1) }
func (h *fakeVIPHost) count(ip net.IP, delta int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refs[ip.String()] += delta
}
func (h *fakeVIPHost) users(vip string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refs[vip]
}

// A VIP left on loopback still attracts its traffic, with nothing listening.
func TestServiceReconcile_VIPLeavesLoopback(t *testing.T) {
	withoutPorts := func(svc *types.Service) { svc.Ports = nil }
	deleted := func(svc *types.Service) { svc.Status = types.ServiceStatusDeleted }
	port := mustFreePort(t)
	for _, tc := range []struct {
		name     string
		change   func(*types.Service)
		reserved []int
	}{
		{name: "ports removed", change: withoutPorts},
		{name: "deleted", change: deleted},
		{name: "deleted, with no listener of its own", change: deleted, reserved: []int{port}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeProduction, Node: StaticNodeID("nodeA"), ReservedHostPorts: tc.reserved})
			if err != nil {
				t.Fatal(err)
			}
			host := &fakeVIPHost{refs: map[string]int{}}
			dp.vipHost = host
			t.Cleanup(func() { dp.proxy.Shutdown(context.Background()) })

			svc := metricsService("id-a", "api", "prod", port, 1234, "127.0.0.0/8")
			svc.Discovery = &types.ServiceDiscovery{VIP: "127.0.0.1"}
			update := func(svc *types.Service) {
				dp.handleServiceWatchEvent(context.Background(), store.WatchEvent{Type: store.WatchEventUpdated, Resource: svc})
			}
			update(svc)
			if host.users("127.0.0.1") != 1 {
				t.Fatal("the VIP was not put on loopback")
			}
			next := *svc
			tc.change(&next)
			update(&next)
			dp.proxy.draining.Wait()
			if n := host.users("127.0.0.1"); n != 0 {
				t.Errorf("the VIP has %d users on loopback, want none", n)
			}
		})
	}
}

func untypedRecord(t *testing.T, svc *types.Service) interface{} {
	t.Helper()
	b, err := json.Marshal(svc)
	if err != nil {
		t.Fatal(err)
	}
	var v interface{}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func openListeners(dp *Subsystem) map[string]int {
	dp.proxy.mu.Lock()
	defer dp.proxy.mu.Unlock()
	out := map[string]int{}
	for key := range dp.proxy.listeners {
		out[key.serviceID]++
	}
	return out
}

package startup

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/internal/agent"
	dnssub "github.com/runestack/rune/internal/agent/dns"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/vip"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/orderedlog"
	"github.com/runestack/rune/pkg/types"
)

// testBoot is what mustBuildNode needs, on a throwaway store.
func testBoot(t *testing.T, role, acmeDirectory string) (*boot, *controlPlane) {
	t.Helper()
	logger := log.NewTestLogger()
	bs := store.NewBadgerStore(logger)
	if err := bs.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bs.Close() })
	olog := orderedlog.NewBadgerBackend(bs.DB(), orderedlog.BackendOptions{Logger: logger})
	if err := olog.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = olog.Close() })

	b := &boot{
		ctx: t.Context(), logger: logger, identity: agent.Identity{NodeID: "node-a"},
		flags: &Flags{DevMode: true, DataDir: t.TempDir(), GPUProvider: "none", NodeRole: role, ACMEDirectory: acmeDirectory},
	}
	alloc, err := vip.New(olog, vip.Options{CIDR: "10.96.0.0/16", SkipRouteCheck: true, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	if err := alloc.Bootstrap(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = alloc.Close() })
	cp := &controlPlane{store: bs, olog: olog, vip: alloc}
	candidates := dnsBindCandidates
	dnsBindCandidates = func(bool, log.Logger) []string { return []string{"127.0.0.1:0"} }
	t.Cleanup(func() { dnsBindCandidates = candidates })
	return b, cp
}

// A container keeps the settings it was created with, so the orchestrator
// starts only with a wiring.Node, and that has to be complete. Anything
// missing here is missing from every container created on this node: one
// without DNSServers cannot look up services for as long as it lives.
//
// It fails when a field is added to wiring.Node and not set by nodeWiring,
// and when a subsystem containers need is not on the node or not registered
// with the agent. The agent is never started, which is how Run calls this.
func TestNodeWiring_IsCompleteBeforeTheAgentStarts(t *testing.T) {
	b, cp := testBoot(t, "", "")
	n := mustBuildNode(b, cp)
	for _, sub := range []agent.Subsystem{n.dataplane, n.dns, n.volumes} {
		if reflect.ValueOf(sub).IsNil() {
			t.Fatalf("mustBuildNode leaves its %T unset", sub)
		}
		if err := n.agent.Register(sub); err == nil {
			t.Errorf("mustBuildNode does not register its %T", sub)
		}
	}

	// Which bridges this machine has must not decide the test.
	dns, err := dnssub.New(dnssub.Config{
		Zone:      dnssub.NewStoreZone(cp.store, nil, b.logger),
		BindAddrs: []string{"127.0.0.123:53", "172.17.0.1:53"},
		Logger:    b.logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	n.dns = dns
	w := nodeWiring(b, cp, n)
	v := reflect.ValueOf(w)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			t.Errorf("nodeWiring leaves %s unset", v.Type().Field(i).Name)
		}
	}
	if !slices.Equal(w.DNSServers, []string{"172.17.0.1"}) {
		t.Errorf("DNSServers = %v, want the bridge gateway only", w.DNSServers)
	}
}

// Each setting the ingress controller takes from the node.
func TestIngressUpstreams_IsComplete(t *testing.T) {
	b, cp := testBoot(t, "edge", "")
	n := mustBuildNode(b, cp)
	cfg := ingressUpstreams(n.agent, n)
	for name, set := range map[string]bool{"Cache": cfg.Cache != nil, "NodeID": cfg.NodeID != "", "Targets": cfg.Targets != nil} {
		if !set {
			t.Errorf("ingressUpstreams leaves %s unset", name)
		}
	}
}

// Start order. Containers are already being created when the agent starts, so
// DNS must not wait behind the volumes, which are mounted one after another.
// Ingress reads the dataplane's cache. It also stops first, so its requests
// still waiting for an answer finish before the dataplane cuts idle
// connections.
func TestSubsystemOrder(t *testing.T) {
	var got []string
	for _, register := range subsystems {
		name := runtime.FuncForPC(reflect.ValueOf(register).Pointer()).Name()
		got = append(got, name[strings.LastIndex(name, ".register")+len(".register"):])
	}
	want := []string{"NodeInfo", "Dataplane", "DNS", "Volumes", "Forwarder", "Ingress"}
	if !slices.Equal(got, want) {
		t.Errorf("subsystems start in order %v, want %v", got, want)
	}
}

// Let's Encrypt checks a host by calling it on :80 and counts failed tries, so
// nothing may ask for a certificate before ingress listens there.
func TestCertificatesAreRequestedOnceIngressListens(t *testing.T) {
	free := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	httpAddr := fmt.Sprintf("127.0.0.1:%d", free())
	asked := make(chan error, 100)
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, err := net.Dial("tcp", httpAddr)
		if err == nil {
			_ = conn.Close()
		}
		asked <- err
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	t.Cleanup(ca.Close)
	b, cp := testBoot(t, "edge", ca.URL)
	b.flags.IngressHTTP, b.flags.IngressHTTPS = httpAddr, "127.0.0.1:0"
	port := free() // the dataplane listens here
	svc := &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "web",
		Ports:     []types.ServicePort{{Name: "http", Port: port}},
		Discovery: &types.ServiceDiscovery{VIP: "127.0.0.1"},
		Expose:    &types.ServiceExpose{Port: "http", Host: "web.example.test", TLS: &types.ExposeServiceTLS{Auto: true}}}
	if err := cp.store.Create(t.Context(), types.ResourceTypeService, "default", "web", svc); err != nil {
		t.Fatal(err)
	}

	n := mustBuildNode(b, cp)
	time.Sleep(300 * time.Millisecond) // building a node takes longer in reality
	stop := mustStartAgent(b, cp, n)
	defer stop()
	select {
	case err := <-asked:
		if err != nil {
			t.Fatalf("asked for a certificate while ingress didn't listen: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("never asked for a certificate")
	}
}

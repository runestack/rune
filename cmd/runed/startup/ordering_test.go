package startup

import (
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/runestack/rune/internal/agent"
	dnssub "github.com/runestack/rune/internal/agent/dns"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/orderedlog"
)

// A container keeps the settings it was created with, so the orchestrator
// starts only with a wiring.Node, and that has to be complete. Anything
// missing here is missing from every container created on this node: one
// without DNSServers cannot look up services for as long as it lives.
//
// It fails when a field is added to wiring.Node and not set by nodeWiring,
// and when a subsystem containers need is not on the node or not registered
// with the agent. The agent is never started, which is how Run calls this.
func TestNodeWiring_IsCompleteBeforeTheAgentStarts(t *testing.T) {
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
		flags: &Flags{DevMode: true, DataDir: t.TempDir(), GPUProvider: "none"},
	}
	cp := &controlPlane{store: bs, olog: olog}
	candidates := dnsBindCandidates
	dnsBindCandidates = func(bool, log.Logger) []string { return []string{"127.0.0.1:0"} }
	t.Cleanup(func() { dnsBindCandidates = candidates })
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
		Zone:      dnssub.NewStoreZone(bs, nil, logger),
		BindAddrs: []string{"127.0.0.123:53", "172.17.0.1:53"},
		Logger:    logger,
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

// Start order. Containers are already being created when the agent starts, so
// DNS must not wait behind the volumes, which are mounted one after another.
// Ingress reads the dataplane's cache.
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

package dataplane

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/types"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// inOwnNetwork runs the test in a network namespace of its own. Without root
// it skips; RUNE_REQUIRE_NETNS, set in CI's root job, makes that a failure.
func inOwnNetwork(t *testing.T) {
	t.Helper()
	skip := t.Skipf
	if os.Getenv("RUNE_REQUIRE_NETNS") != "" {
		skip = t.Fatalf
	}
	if os.Getuid() != 0 {
		skip("needs root, for a network namespace")
	}
	runtime.LockOSThread() // never unlocked: the thread ends with the test
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		skip("no network namespace: %v", err)
	}
}

func TestNodeNetworks(t *testing.T) {
	inOwnNetwork(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	link := func(l netlink.Link, addr string, master string) {
		t.Helper()
		if master != "" {
			br, err := netlink.LinkByName(master)
			must(err)
			l.Attrs().MasterIndex = br.Attrs().Index
		}
		must(netlink.LinkAdd(l))
		must(netlink.LinkSetUp(l))
		if addr != "" {
			a, err := netlink.ParseAddr(addr)
			must(err)
			must(netlink.AddrAdd(l, a))
		}
	}
	lo, err := netlink.LinkByName("lo")
	must(err)
	must(netlink.LinkSetUp(lo))
	named := func(name string) netlink.LinkAttrs { return netlink.LinkAttrs{Name: name} }
	link(&netlink.Bridge{LinkAttrs: named("docker0")}, "172.18.0.1/24", "")
	link(&netlink.Veth{LinkAttrs: named("veth1"), PeerName: "veth1c"}, "", "docker0")
	link(&netlink.Bridge{LinkAttrs: named("vmbr0")}, "192.0.2.1/24", "")
	link(&netlink.Veth{LinkAttrs: named("veth2"), PeerName: "veth2c"}, "", "vmbr0")
	link(&netlink.Dummy{LinkAttrs: named("card0")}, "", "vmbr0")
	link(&netlink.Dummy{LinkAttrs: named("lan0")}, "10.1.0.1/24", "")
	link(&netlink.Veth{LinkAttrs: named("eth0"), PeerName: "eth0p"}, "203.0.113.7/24", "")
	must(netlink.RouteAdd(&netlink.Route{Gw: net.ParseIP("203.0.113.1")}))
	// A container can be the gateway to a network, such as a VPN.
	docker0, err := netlink.LinkByName("docker0")
	must(err)
	_, vpn, _ := net.ParseCIDR("10.8.0.0/24")
	must(netlink.RouteAdd(&netlink.Route{Dst: vpn, Gw: net.ParseIP("172.18.0.5"), LinkIndex: docker0.Attrs().Index}))

	n := newNodeNetworks()
	for src, want := range map[string]bool{
		"127.0.0.1":    false,
		"203.0.113.7":  false, // the node's own address
		"172.18.0.5":   false, // a container
		"192.0.2.9":    true,  // the bridge includes a network card
		"10.1.0.9":     true,  // a neighbour
		"203.0.113.9":  true,  // a veth with the default route
		"198.51.100.1": true,  // beyond the gateway
	} {
		got, err := n.outside(net.ParseIP(src))
		if err != nil {
			t.Errorf("%s: %v", src, err)
		} else if got != want {
			t.Errorf("%s is outside: got %v, want %v", src, got, want)
		}
	}
	must(netlink.RouteDel(&netlink.Route{Gw: net.ParseIP("203.0.113.1")}))
	if _, err := n.outside(net.ParseIP("198.51.100.1")); err == nil {
		t.Error("a caller with no route back was classified")
	}
}

// Containers that start or stop interrupt the look at an interface. That must
// not get a caller on this node refused.
func TestNodeNetworks_InterruptedLook(t *testing.T) {
	interrupted := fmt.Errorf("list the interfaces: %w", netlink.ErrDumpInterrupted)
	looks, failures := 0, 0
	n := newNodeNetworks()
	n.look = func(int) (bool, error) {
		looks++
		if looks <= failures {
			return false, interrupted
		}
		return true, nil
	}
	look := func(fail int, want, wantErr bool) {
		t.Helper()
		looks, failures = 0, fail
		start := time.Now()
		got, err := n.linkOutside(1)
		if got != want || (err != nil) != wantErr {
			t.Errorf("after %d failures: got %v, %v", fail, got, err)
		}
		if took := time.Since(start); took > maxLook+time.Second {
			t.Errorf("a caller waited %s", took)
		}
	}
	const always = 1 << 30
	expire := func(outside bool, age time.Duration) {
		n.byIndex[1] = linkOrigin{outside: outside, found: time.Now().Add(-age)}
	}

	look(always, false, true) // nothing known yet
	look(always, false, true)
	if looks != 0 {
		t.Error("looked again at once, with other callers waiting")
	}
	delete(n.byIndex, 1)
	look(minLooks-1, false, false) // works however slow the machine is
	if looks != minLooks {
		t.Errorf("looked %d times", looks)
	}
	known := n.byIndex[1]
	known.until = time.Now()
	n.byIndex[1] = known
	look(always, false, false) // the answer just found
	for _, outside := range []bool{true, false} {
		expire(outside, 50*time.Second)
		look(always, outside, false) // the last answer, whichever it was
		look(always, outside, false)
		if looks != 0 {
			t.Error("looked again at once, with other callers waiting")
		}
	}
	expire(false, 70*time.Second)
	look(always, false, true) // but not one this old
	expire(true, 0)
	look(0, false, false) // and only until a look works again

	// On a busy node a single look can take all the time there is.
	delete(n.byIndex, 1)
	looks = 0
	n.look = func(int) (bool, error) {
		time.Sleep(maxLook)
		if looks++; looks < minLooks {
			return false, netlink.ErrDumpInterrupted
		}
		return true, nil
	}
	if outside, err := n.linkOutside(1); outside || err != nil {
		t.Errorf("slow looks: got %v, %v", outside, err)
	}

	// Any other failure won't go away by looking again.
	expire(false, 0)
	looks = 0
	n.look = func(int) (bool, error) { looks++; return false, errors.New("broken") }
	if got, err := n.linkOutside(1); got || err != nil || looks != 1 {
		t.Errorf("got %v, %v after %d looks", got, err, looks)
	}
}

func TestNodeNetworks_WhileContainersComeAndGo(t *testing.T) {
	inOwnNetwork(t)
	h, err := netlink.NewHandle(unix.NETLINK_ROUTE) // for use from another thread
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	veth := func(name string) *netlink.Veth {
		return &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name}, PeerName: name + "p"}
	}
	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "docker0"}}
	if err := h.LinkAdd(br); err != nil {
		t.Fatal(err)
	}
	docker0, err := h.LinkByName("docker0")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		v := veth(fmt.Sprintf("v%d", i))
		v.MasterIndex = docker0.Attrs().Index
		if err := h.LinkAdd(v); err != nil {
			t.Fatal(err)
		}
	}
	index := docker0.Attrs().Index
	n := newNodeNetworks()
	if outside, err := n.linkOutside(index); err != nil || outside {
		t.Fatalf("before: outside %v, %v", outside, err)
	}
	defer every(20*time.Millisecond, func() {
		_ = h.LinkAdd(veth("new"))
		_ = h.LinkDel(veth("new"))
	})()

	interrupted := 0
	for i := range 100 {
		if _, err := holdsOnlyContainers(index); err != nil {
			interrupted++
		}
		// Every caller has to look again. If that fails as well, as it can on a
		// busy machine, the last answer counts.
		known := n.byIndex[index]
		known.until = time.Time{}
		n.byIndex[index] = known
		if outside, err := n.linkOutside(index); err != nil || outside {
			t.Fatalf("look %d: outside %v, %v", i, outside, err)
		}
	}
	t.Logf("%d of 100 single looks were interrupted", interrupted)
}

// A service is for callers on this node, unless its policy names others.
func TestEvaluatePolicy_CallersOutsideTheNode(t *testing.T) {
	neighbour := net.ParseIP("198.51.100.1")
	if routes, err := netlink.RouteGet(neighbour); err != nil || len(routes) == 0 {
		t.Skip("needs a default route")
	}
	dp := startDataplane(t)
	allowing := func(cidrs ...string) *types.ServiceNetworkPolicy {
		p := &types.ServiceNetworkPolicy{}
		for _, c := range cidrs {
			p.Ingress = append(p.Ingress, types.IngressRule{From: []types.NetworkPolicyPeer{{CIDR: c}}})
		}
		return p
	}
	for _, tc := range []struct {
		name   string
		policy *types.ServiceNetworkPolicy
		src    net.IP
		want   policy.Reason
	}{
		{"neighbour, no policy", nil, neighbour, policy.ReasonDeniedOutsideNode},
		{"node, no policy", nil, net.ParseIP("127.0.0.1"), policy.ReasonNoPolicy},
		{"neighbour, allowed", allowing("198.51.100.0/24"), neighbour, policy.ReasonAllowedByCIDR},
		{"neighbour, not allowed", allowing("10.0.0.0/8"), neighbour, policy.ReasonDeniedNoMatch},
		{"neighbour, only egress rules", &types.ServiceNetworkPolicy{Egress: []types.EgressRule{{To: []types.NetworkPolicyPeer{{CIDR: "0.0.0.0/0"}}}}}, neighbour, policy.ReasonDeniedOutsideNode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := metricsService("id-a", "api", "prod", 8080, 80, "")
			svc.NetworkPolicy = tc.policy
			dp.syncPolicy(svc)
			for _, proto := range []string{"tcp", "udp"} {
				res := dp.evaluatePolicy("id-a", tc.src, net.ParseIP("10.96.0.2"), 8080, proto)
				if res.Reason != tc.want {
					t.Errorf("%s: got %q, want %q", proto, res.Reason, tc.want)
				}
			}
		})
	}
}

func BenchmarkNodeNetworks(b *testing.B) {
	n := newNodeNetworks()
	for b.Loop() {
		_, _ = n.outside(net.IPv4(198, 51, 100, 1))
	}
}

// every calls f in the background until the returned function is called.
func every(d time.Duration, f func()) (stop func()) {
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-time.After(d):
				f()
			}
		}
	}()
	return func() { close(done); <-stopped }
}

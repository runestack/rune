package vip

import (
	"errors"
	"net"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// inEmptyNetwork runs the test in a network namespace of its own. Without
// root it skips; RUNE_REQUIRE_NETNS, set in CI's root job, makes that a
// failure.
func inEmptyNetwork(t *testing.T) {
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

func cidr(t *testing.T, s string) *net.IPNet {
	t.Helper()
	ip, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	return &net.IPNet{IP: ip, Mask: n.Mask}
}

// asNode sets up a node with a default route through eth0 and a container
// behind docker0.
func asNode(t *testing.T) (eth0 netlink.Link) {
	t.Helper()
	inEmptyNetwork(t)
	for name, addr := range map[string]string{"lo": "10.96.0.2/32", "eth0": "203.0.113.7/24", "docker0": "172.18.0.1/24"} {
		if name != "lo" {
			if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
				t.Fatal(err)
			}
		}
		link, err := netlink.LinkByName(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := netlink.LinkSetUp(link); err != nil {
			t.Fatal(err)
		}
		if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: cidr(t, addr)}); err != nil {
			t.Fatal(err)
		}
		if name == "eth0" {
			eth0 = link
		}
	}
	if err := netlink.RouteAdd(&netlink.Route{Gw: net.IPv4(203, 0, 113, 1)}); err != nil {
		t.Fatal(err)
	}
	return eth0
}

// via says where a packet goes: "node", "dropped", or its gateway.
func via(t *testing.T, dst string, fromContainer bool) string {
	t.Helper()
	opts := &netlink.RouteGetOptions{}
	if fromContainer {
		opts.Iif, opts.SrcAddr = "docker0", net.IPv4(172, 18, 0, 5)
	}
	routes, err := netlink.RouteGetWithOptions(net.ParseIP(dst), opts)
	switch {
	case errors.Is(err, unix.EINVAL):
		return "dropped"
	case err != nil:
		return err.Error()
	case routes[0].Type == unix.RTN_LOCAL:
		return "node"
	}
	return routes[0].Gw.String()
}

func TestHoldRange(t *testing.T) {
	eth0 := asNode(t)
	serviceRange := cidr(t, "10.96.0.0/16")
	want := func(when, dst string, fromContainer bool, want string) {
		t.Helper()
		if got := via(t, dst, fromContainer); got != want {
			t.Errorf("%s: %s, from a container %v: got %s, want %s", when, dst, fromContainer, got, want)
		}
	}
	want("before", "10.96.0.3", true, "203.0.113.1")
	for range 2 { // the rules outlive runed, so the next start finds them
		if err := HoldRange(serviceRange); err != nil {
			t.Fatal(err)
		}
		want("held", "10.96.0.3", true, "dropped")
		want("held", "10.96.0.2", true, "node")
		want("held", "198.51.100.1", true, "203.0.113.1")
		// An admin can be logged in from a real machine in the range.
		want("held", "10.96.50.1", false, "203.0.113.1")
		if err := checkRouteCollision(serviceRange); err != nil {
			t.Errorf("our own rules stop runed from starting: %v", err)
		}
	}

	// The node still follows a VPN's rules, and an admin can make exceptions
	// for containers.
	if err := netlink.RouteAdd(&netlink.Route{Dst: cidr(t, "10.96.50.0/24"), Gw: net.IPv4(203, 0, 113, 50), Table: 100, LinkIndex: eth0.Attrs().Index}); err != nil {
		t.Fatal(err)
	}
	addRule := func(priority int) {
		t.Helper()
		r := netlink.NewRule()
		r.Priority, r.Dst, r.Table = priority, cidr(t, "10.96.50.0/24"), 100
		if err := netlink.RuleAdd(r); err != nil {
			t.Fatal(err)
		}
	}
	addRule(5210)
	want("with a VPN", "10.96.50.1", false, "203.0.113.50")
	want("with a VPN", "10.96.50.1", true, "dropped")
	addRule(dropRange)
	addRule(1000)
	want("with an exception", "10.96.50.1", true, "203.0.113.50")
	want("with an exception", "10.96.0.3", true, "dropped")

	// A reinstall can use another range.
	if err := HoldRange(cidr(t, "10.97.0.0/16")); err != nil {
		t.Fatal(err)
	}
	want("another range", "10.96.0.3", true, "203.0.113.1")
	want("another range", "10.97.0.3", true, "dropped")
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 3+3+3 { // the kernel's, ours above, and HoldRange's
		t.Errorf("got rules %v", rules)
	}
}

// The first start after an upgrade finds connections Docker has already
// rewritten. Their retries must not arrive under the node's address. Later
// starts have nothing to clear.
func TestHoldRange_ForgetsEarlierConnections(t *testing.T) {
	inEmptyNetwork(t)
	container, node := net.IPv4(172, 18, 0, 5).To4(), net.IPv4(203, 0, 113, 7).To4()
	connect := func(dst net.IP) {
		t.Helper()
		if err := netlink.ConntrackCreate(netlink.ConntrackTable, unix.AF_INET, &netlink.ConntrackFlow{
			FamilyType: unix.AF_INET, TimeOut: 100,
			Forward:   netlink.IPTuple{Protocol: unix.IPPROTO_TCP, SrcIP: container, SrcPort: 40000, DstIP: dst, DstPort: 80},
			Reverse:   netlink.IPTuple{Protocol: unix.IPPROTO_TCP, SrcIP: dst, SrcPort: 80, DstIP: node, DstPort: 40000},
			ProtoInfo: &netlink.ProtoInfoTCP{State: nl.TCP_CONNTRACK_SYN_SENT},
		}); err != nil {
			t.Fatal(err)
		}
	}
	known := func() []string {
		t.Helper()
		flows, err := netlink.ConntrackTableList(netlink.ConntrackTable, unix.AF_INET)
		if err != nil {
			t.Fatal(err)
		}
		var dsts []string
		for _, f := range flows {
			dsts = append(dsts, f.Forward.DstIP.String())
		}
		slices.Sort(dsts)
		return dsts
	}
	service, elsewhere := net.IPv4(10, 96, 0, 3).To4(), net.IPv4(198, 51, 100, 1).To4()
	connect(service)
	connect(elsewhere)
	for _, want := range [][]string{{"198.51.100.1"}, {"10.96.0.3", "198.51.100.1"}} {
		if err := HoldRange(cidr(t, "10.96.0.0/16")); err != nil {
			t.Fatal(err)
		}
		if got := known(); !slices.Equal(got, want) {
			t.Errorf("got connections to %v, want %v", got, want)
		}
		connect(service)
	}
}

// With the drop on its own, even for a moment, an admin logged in from a
// machine in the range would be cut off.
func TestHoldRange_NeverDropsTheNodesOwnPackets(t *testing.T) {
	inEmptyNetwork(t)
	events, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_IPV4_RULE)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	if err := errors.Join(HoldRange(cidr(t, "10.96.0.0/16")), HoldRange(cidr(t, "10.97.0.0/16"))); err != nil {
		t.Fatal(err)
	}
	last := netlink.NewRule() // so that the test knows when it has seen all
	last.Priority, last.Table = 1, 100
	if err := netlink.RuleAdd(last); err != nil {
		t.Fatal(err)
	}

	skips, drops := map[string]bool{}, 0
	for {
		msgs, _, err := events.Receive()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			priority, dst := ruleIn(t, m.Data)
			added := m.Header.Type == unix.RTM_NEWRULE
			switch priority {
			case last.Priority:
				if drops != 3 {
					t.Errorf("the drop came and went %d times, want 3", drops)
				}
				return
			case skipForNode:
				skips[dst] = added
			case dropRange:
				drops++
				if !skips[dst] {
					t.Errorf("the drop for %s (added: %v) was there without its exception", dst, added)
				}
			}
		}
	}
}

// ruleIn reads the priority and the destination out of a rule message.
func ruleIn(t *testing.T, data []byte) (priority int, dst string) {
	t.Helper()
	attrs, err := nl.ParseRouteAttr(data[unix.SizeofRtMsg:])
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range attrs {
		switch a.Attr.Type {
		case nl.FRA_PRIORITY:
			priority = int(nl.NativeEndian().Uint32(a.Value))
		case nl.FRA_DST:
			dst = net.IP(a.Value).String()
		}
	}
	return priority, dst
}

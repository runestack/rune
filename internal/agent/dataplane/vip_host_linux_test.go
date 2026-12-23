package dataplane

import (
	"net"
	"os"
	"runtime"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Between a VIP leaving the node and runed's next start, only the rules keep
// connections to it here.
func TestLocalVIPHost_RangeIsHeldWhenAVIPLeaves(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root, for a network namespace")
	}
	runtime.LockOSThread() // never unlocked: the thread ends with the test
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		t.Skipf("no network namespace: %v", err)
	}
	_, serviceRange, _ := net.ParseCIDR("10.96.0.0/16")
	host := newLocalVIPHost(serviceRange)
	ip := net.ParseIP("10.96.0.3")
	if err := host.add(ip); err != nil {
		t.Fatal(err)
	}
	host.remove(ip)
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if r.Dst != nil && r.Dst.String() == serviceRange.String() && r.IifName == "" {
			return
		}
	}
	t.Errorf("nothing holds the range: got rules %v", rules)
}

//go:build linux

package vip

import (
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The priorities and the protocol mark the rules HoldRange adds as ours.
// Priorities have to differ from other programs' and leave room for an admin's
// rules before them.
const (
	ruleProtocol = 82
	skipForNode  = 1082
	dropRange    = 1083
	afterRange   = 1084
)

// HoldRange drops packets that others send through this node to service
// addresses that aren't on it. A container on this node therefore reaches a
// service address either directly, with its own address, or not at all. The
// dataplane goes by that address.
//
// The node's own packets aren't affected: there can be real machines with
// addresses in the range, and an admin may be logged in from one. They skip the
// drop rather than going to the main table, because a VPN's rule may apply.
//
// Addresses on the node take precedence over the rules, which stay when runed
// exits.
func HoldRange(serviceRange *net.IPNet) error {
	// The drop comes last, so that the node is never cut off in between.
	after, skip, drop := rangeRule(afterRange), rangeRule(skipForNode), rangeRule(dropRange)
	after.Type = unix.FR_ACT_NOP
	skip.Dst, skip.IifName, skip.Goto = serviceRange, "lo", afterRange
	drop.Dst, drop.Type = serviceRange, unix.FR_ACT_BLACKHOLE
	added := false
	for _, rule := range []*netlink.Rule{after, skip, drop} {
		err := netlink.RuleAdd(rule)
		if err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("add routing rule %d for %s: %w", rule.Priority, serviceRange, err)
		}
		added = err == nil
	}
	if added {
		// The rewrites from before the rules would outlast them.
		filter := &netlink.ConntrackFilter{}
		if err := filter.AddIPNet(netlink.ConntrackOrigDstIP, serviceRange); err != nil {
			return err
		}
		if _, err := netlink.ConntrackDeleteFilter(netlink.ConntrackTable, unix.AF_INET, filter); err != nil {
			return fmt.Errorf("forget earlier connections to %s: %w", serviceRange, err)
		}
	}
	return removeOldRules(serviceRange)
}

func rangeRule(priority int) *netlink.Rule {
	r := netlink.NewRule()
	r.Family, r.Priority, r.Protocol = netlink.FAMILY_V4, priority, ruleProtocol
	return r
}

// removeOldRules removes our rules for any other range. A reinstall can have
// changed it.
func removeOldRules(serviceRange *net.IPNet) error {
	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("list routing rules: %w", err)
	}
	slices.Reverse(rules) // the drop before the rule that skips it
	for _, r := range rules {
		if r.Protocol != ruleProtocol || r.Dst == nil || r.Dst.String() == serviceRange.String() {
			continue
		}
		if err := netlink.RuleDel(&r); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove routing rule %d for %s: %w", r.Priority, r.Dst, err)
		}
	}
	return nil
}

// checkRouteCollision returns an error if any existing host route
// overlaps the supplied IPNet. Used at Bootstrap to catch the
// "configured 10.96.0.0/16 but the host already has a 10.96.0.0/24
// route from another VPN" mistake before it becomes a routing
// black hole.
func checkRouteCollision(ipnet *net.IPNet) error {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		// Don't refuse to start over a netlink failure; log via the
		// caller and continue. Returning an error here would block
		// startup on container hosts where netlink may be restricted.
		return nil
	}
	for _, r := range routes {
		if r.Dst == nil {
			continue
		}
		// Skip default routes (0.0.0.0/0, ::/0). These are the gateway
		// entries present on every cloud VM and don't represent a real
		// address claim — they "overlap" every CIDR but never indicate
		// a routing conflict.
		if ones, _ := r.Dst.Mask.Size(); ones == 0 {
			continue
		}
		if cidrsOverlap(r.Dst, ipnet) {
			return fmt.Errorf("existing route %s overlaps cluster CIDR %s", r.Dst.String(), ipnet.String())
		}
	}
	return nil
}

func cidrsOverlap(a, b *net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}

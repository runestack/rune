package dataplane

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// originTTL is how long an interface's classification is kept. Networks
// rarely change, and looking takes a few kernel calls.
const originTTL = 10 * time.Second

// The kernel breaks off a listing when an interface comes or goes meanwhile,
// which happens whenever a container starts or stops. Looking again nearly
// always works at once, so a caller waits for maxLook, or minLooks on a busy
// node. After a failure the next look is lookAgain later, so that callers don't
// queue up, and an answer younger than originMaxAge is used meanwhile.
const (
	maxLook      = 100 * time.Millisecond
	minLooks     = 5
	lookWait     = time.Millisecond
	lookAgain    = time.Second
	originMaxAge = time.Minute
)

// nodeNetworks tells callers on this node from those outside it.
type nodeNetworks struct {
	mu      sync.Mutex
	byIndex map[int]linkOrigin
	look    func(index int) (containers bool, err error)
}

type linkOrigin struct {
	outside bool
	err     error     // why there is no answer
	found   time.Time // when outside was found out
	until   time.Time // when to look again
}

func newNodeNetworks() *nodeNetworks {
	return &nodeNetworks{byIndex: map[int]linkOrigin{}, look: holdsOnlyContainers}
}

// outside reports whether replies to src leave the node. Where a connection's
// replies go can't be faked, unlike its source address.
func (n *nodeNetworks) outside(src net.IP) (bool, error) {
	routes, err := netlink.RouteGet(src)
	if err != nil {
		return false, fmt.Errorf("find the route to %s: %w", src, err)
	}
	if len(routes) == 0 {
		return false, fmt.Errorf("no route to %s", src)
	}
	if routes[0].Type == unix.RTN_LOCAL {
		return false, nil
	}
	return n.linkOutside(routes[0].LinkIndex)
}

// linkOutside reports whether an interface leads off the node.
func (n *nodeNetworks) linkOutside(index int) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	known := n.byIndex[index]
	if time.Now().Before(known.until) {
		return known.outside, known.err
	}
	start := time.Now()
	containers, err := n.look(index)
	for looks := 1; errors.Is(err, netlink.ErrDumpInterrupted) && (looks < minLooks || time.Since(start) < maxLook); looks++ {
		time.Sleep(lookWait)
		containers, err = n.look(index)
	}
	now := time.Now()
	if err == nil {
		known = linkOrigin{outside: !containers, found: now, until: now.Add(originTTL)}
	} else {
		known.until, known.err = now.Add(lookAgain), nil
		if now.Sub(known.found) > originMaxAge {
			known.err = err
		}
	}
	n.byIndex[index] = known
	return known.outside, known.err
}

// holdsOnlyContainers reports whether an interface leads to containers or
// virtual machines on this node, and nowhere else. A bridge can also include
// the node's network card, and inside a container the way out is a veth.
func holdsOnlyContainers(index int) (bool, error) {
	link, err := netlink.LinkByIndex(index)
	if err != nil {
		return false, fmt.Errorf("look up interface %d: %w", index, err)
	}
	if link.Type() != "bridge" && link.Type() != "veth" {
		return false, nil
	}
	routes, err := netlink.RouteList(link, unix.AF_INET)
	if err != nil {
		return false, fmt.Errorf("list the routes of %s: %w", link.Attrs().Name, err)
	}
	for _, r := range routes {
		if r.Dst == nil || r.Dst.IP.IsUnspecified() {
			return false, nil
		}
	}
	links, err := netlink.LinkList()
	if err != nil {
		return false, fmt.Errorf("list the interfaces: %w", err)
	}
	for _, port := range links {
		if port.Attrs().MasterIndex == index && port.Type() != "veth" && port.Type() != "tuntap" {
			return false, nil
		}
	}
	return true, nil
}

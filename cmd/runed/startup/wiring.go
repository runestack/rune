package startup

import (
	"net"
	"strings"

	dnssub "github.com/runestack/rune/internal/agent/dns"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
)

// nodeWiring collects what creating an instance needs from the node. Every
// part is known once the subsystems are registered, so this needs the node
// built, not running.
func nodeWiring(b *boot, cp *controlPlane, n *node) wiring.Node {
	logger := b.logger
	w := wiring.Node{ID: b.identity.NodeID}
	if n.volumes != nil {
		w.Mounts = n.volumes
	}

	// Endpoints go to the OrderedLog, where the dataplane reads them when it
	// starts, so publishing before then loses nothing.
	if pub, err := dnssub.NewEndpointPublisher(cp.olog, logger.WithComponent("endpoint-publisher")); err != nil {
		logger.Warn("Endpoint publisher disabled", log.Err(err))
	} else {
		w.Publisher = pub
	}

	// The addresses Rune's DNS server binds, without which a container
	// inherits the host's /etc/resolv.conf and cannot resolve
	// `<service>.<namespace>.rune`. The search domain makes bare
	// service names ("mongo") resolve inside the same namespace.
	if n.dns != nil {
		w.DNSServers = dnsServerIPs(n.dns.BindAddrs())
		w.DNSSearch = []string{"rune."}
		if len(w.DNSServers) > 0 {
			logger.Info("Container DNS injection enabled",
				log.Str("servers", strings.Join(w.DNSServers, ",")))
		} else {
			logger.Warn("DNS subsystem has no bind addresses; container DNS injection skipped")
		}
	}
	return w
}

// dnsServerIPs strips the :port suffix from each "host:port" bind
// address and returns the container-reachable IPs in stable order.
// docker's --dns flag wants addresses, not host:port pairs (it always
// queries on 53).
//
// Loopback addresses (e.g. the 127.0.0.123 host bind) are dropped:
// inside a container 127.x.x.x is the container's *own* loopback, not
// the host's, so injecting one as a nameserver gives every container a
// dead resolver entry — lookups hit it first and intermittently fail
// with ENOTFOUND. Only bridge-gateway addresses are reachable from a
// container network namespace.
func dnsServerIPs(bindAddrs []string) []string {
	out := make([]string, 0, len(bindAddrs))
	seen := make(map[string]struct{}, len(bindAddrs))
	for _, addr := range bindAddrs {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			continue
		}
		ip := net.ParseIP(host)
		if ip == nil || ip.IsLoopback() {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		out = append(out, host)
	}
	return out
}

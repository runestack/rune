package dataplane

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// dialTimeout is how long an instance may take to accept a connection.
const dialTimeout = 5 * time.Second

// ingressDomain ends the names the ingress dials instances by. The name holds
// the service port and the instance, so the ingress keeps a separate pool of
// connections for each, and dialIngress knows which listener a connection
// belongs to.
const ingressDomain = "rune-ingress"

var errIngressGone = errors.New("the service's port or the instance is gone")

func ingressAddr(serviceID string, servicePort int, ip, targetPort string) string {
	raw := net.ParseIP(ip)
	if v4 := raw.To4(); v4 != nil {
		raw = v4
	}
	host := hex.EncodeToString(raw) + "." + strconv.Itoa(servicePort) + "." + serviceID + "." + ingressDomain
	return net.JoinHostPort(host, targetPort)
}

func parseIngressAddr(addr string) (serviceID string, servicePort int, instance string, ok bool) {
	host, targetPort, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, "", false
	}
	rest, found := strings.CutSuffix(host, "."+ingressDomain)
	parts := strings.SplitN(rest, ".", 3)
	if !found || len(parts) != 3 {
		return "", 0, "", false
	}
	raw, err := hex.DecodeString(parts[0])
	port, perr := strconv.Atoi(parts[1])
	if err != nil || perr != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return "", 0, "", false
	}
	return parts[2], port, net.JoinHostPort(net.IP(raw).String(), targetPort), true
}

// dialIngress connects the ingress to the instance named by an address from
// ingressTarget. The connection counts as one of the listener's: removing the
// port or service drains and then cuts it, and it is followed if its instance
// leaves. Other addresses are dialled as they are.
func (pm *ProxyManager) dialIngress(ctx context.Context, addr string) (net.Conn, error) {
	serviceID, port, instance, ok := parseIngressAddr(addr)
	if !ok {
		return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	}
	pm.mu.Lock()
	l := pm.listeners[listenerKey{serviceID: serviceID, port: port, protocol: "tcp"}]
	pm.mu.Unlock()
	if l == nil {
		return nil, errIngressGone
	}
	return l.dialIngress(ctx, instance)
}

func (l *listener) dialIngress(ctx context.Context, instance string) (net.Conn, error) {
	ep, ok := l.instance(instance)
	if !ok || !l.hold() {
		return nil, errIngressGone
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopDial := context.AfterFunc(l.cut, cancel)
	defer stopDial()
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", instance)
	if err != nil {
		l.letGo()
		l.metrics.incTotal(l.service, "tcp", "dial_failed")
		return nil, err
	}
	untrack := l.withdrawals.track(l.serviceID, ep, conn)
	c := &ingressConn{Conn: conn}
	c.setup.Lock() // a cut can come before done is set
	defer c.setup.Unlock()
	// The drain waits for the hold to end, so a cut ends it rather than wait
	// for the ingress to notice.
	stopCut := context.AfterFunc(l.cut, func() {
		reset(conn)
		_ = c.Close()
	})
	c.done = func() {
		stopCut()
		untrack()
		l.letGo()
	}
	return c, nil
}

// instance returns the instance at addr, if it still serves the service.
func (l *listener) instance(addr string) (types.Endpoint, bool) {
	eps, _ := l.cache.Get(l.serviceID)
	port := l.dial.Load().port
	for _, ep := range eps {
		if net.JoinHostPort(ep.IP, strconv.Itoa(ep.TargetPortFor(port))) == addr {
			return ep, true
		}
	}
	return types.Endpoint{}, false
}

// hold counts a connection the ingress opens, unless the listener is closed.
// The accept loop holds the listener's WaitGroup while it adds connections; the
// ingress has nothing like it, so a closed listener could already be waiting.
func (l *listener) hold() bool {
	l.holdMu.Lock()
	defer l.holdMu.Unlock()
	if l.closed() {
		return false
	}
	l.wg.Add(1)
	atomic.AddInt64(&l.active, 1)
	l.metrics.incActive(l.service, "tcp")
	return true
}

func (l *listener) letGo() {
	l.metrics.decActive(l.service, "tcp")
	atomic.AddInt64(&l.active, -1)
	l.wg.Done()
}

// ingressConn is a connection dialIngress made. Closing it releases its hold on
// the listener.
type ingressConn struct {
	net.Conn
	once  sync.Once
	setup sync.Mutex
	done  func()
}

func (c *ingressConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.setup.Lock()
		defer c.setup.Unlock()
		c.done()
	})
	return err
}

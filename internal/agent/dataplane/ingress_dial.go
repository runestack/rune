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
// the instance and the listener, so the ingress keeps a separate pool of
// connections for each, and dialIngress knows which listener a connection
// belongs to. A listener that replaces another for the same port gets new
// names, or connections the old one will cut would be reused for it.
const ingressDomain = "rune-ingress"

var errIngressGone = errors.New("the service's port or the instance is gone")

func ingressAddr(serviceID string, servicePort int, gen uint64, ip, targetPort string) string {
	raw := net.ParseIP(ip)
	if v4 := raw.To4(); v4 != nil {
		raw = v4
	}
	host := hex.EncodeToString(raw) + "." + strconv.Itoa(servicePort) + "." +
		strconv.FormatUint(gen, 10) + "." + serviceID + "." + ingressDomain
	return net.JoinHostPort(host, targetPort)
}

type ingressDest struct {
	serviceID   string
	servicePort int
	gen         uint64
	instance    string // ip:port
}

func parseIngressAddr(addr string) (ingressDest, bool) {
	host, targetPort, err := net.SplitHostPort(addr)
	if err != nil {
		return ingressDest{}, false
	}
	rest, found := strings.CutSuffix(host, "."+ingressDomain)
	parts := strings.SplitN(rest, ".", 4)
	if !found || len(parts) != 4 {
		return ingressDest{}, false
	}
	raw, err := hex.DecodeString(parts[0])
	port, perr := strconv.Atoi(parts[1])
	gen, gerr := strconv.ParseUint(parts[2], 10, 64)
	if err != nil || perr != nil || gerr != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return ingressDest{}, false
	}
	return ingressDest{parts[3], port, gen, net.JoinHostPort(net.IP(raw).String(), targetPort)}, true
}

// dialIngress connects the ingress to the instance named by an address from
// ingressTarget. The connection counts as one of the listener's: removing the
// port or service drains and then cuts it. It is followed if its instance
// leaves, but only its instance's side is seen here, so only an upload that
// stands still is noticed. Other addresses are dialled as they are.
func (pm *ProxyManager) dialIngress(ctx context.Context, addr string) (net.Conn, error) {
	dest, ok := parseIngressAddr(addr)
	if !ok {
		return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	}
	pm.mu.Lock()
	l := pm.listeners[listenerKey{serviceID: dest.serviceID, port: dest.servicePort, protocol: "tcp"}]
	pm.mu.Unlock()
	if l == nil || l.gen != dest.gen {
		return nil, errIngressGone
	}
	return l.dialIngress(ctx, dest.instance)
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
	end := func() {
		reset(conn)
		_ = c.Close()
	}
	stopCut := context.AfterFunc(l.cut, end)
	// Only the instance's side is seen here, so the ingress's own reads and
	// writes tell who spoke last. Until it reads again, the ingress may still
	// hold an answer for a client that stopped reading: that counts as waiting.
	ended := make(chan struct{})
	waiting := func() bool { return !c.instanceSpokeLast.Load() || c.reading.Load() == 0 || unread(conn) > 0 }
	stopIdle := context.AfterFunc(l.stopping, func() { closeWhenIdle(l.idleAtStop, ended, waiting, end, conn) })
	c.done = func() {
		close(ended)
		stopIdle()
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
		ip := net.ParseIP(ep.IP)
		if ip != nil && net.JoinHostPort(ip.String(), strconv.Itoa(ep.TargetPortFor(port))) == addr {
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

	instanceSpokeLast atomic.Bool
	reading           atomic.Int32
}

func (c *ingressConn) Read(b []byte) (int, error) {
	c.reading.Add(1)
	defer c.reading.Add(-1)
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.instanceSpokeLast.Store(true)
	}
	return n, err
}

func (c *ingressConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.instanceSpokeLast.Store(false)
	}
	return n, err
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

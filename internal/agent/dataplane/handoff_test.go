package dataplane

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

// ingressStub listens on one port of every address, offers each connection to
// the dataplane, and answers the rest itself.
func ingressStub(t *testing.T, take func(net.Conn) bool) (port int) {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if !take(conn) {
				_, _ = conn.Write([]byte("ingress"))
				_ = conn.Close()
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// reservedPortDataplane shares a port with an ingressStub. 127.0.0.1 stands
// for the service range, and ::1 for the node's own addresses.
func reservedPortDataplane(t *testing.T, mode Mode) (dp *Subsystem, port int) {
	t.Helper()
	cfg := Config{OrderedLog: newTestOlog(t), Mode: mode, Node: StaticNodeID("nodeA")}
	if mode == ModeProduction {
		_, cfg.ServiceRange, _ = net.ParseCIDR("127.0.0.0/8")
	}
	dp, err := New(cfg)
	require.NoError(t, err)
	dp.markFresh()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		dp.proxy.Shutdown(ctx)
	})
	port = ingressStub(t, dp.TakeConn)
	dp.proxy.cfg.ReservedHostPorts = []int{port}
	return dp, port
}

func vipService(port, targetPort int, proto string) *types.Service {
	return &types.Service{
		ID: "id-a", Name: "api", Namespace: "prod",
		Ports:     []types.ServicePort{{Name: "http", Port: port, TargetPort: targetPort, Protocol: proto}},
		Discovery: &types.ServiceDiscovery{VIP: "127.0.0.1"},
	}
}

// A VIP's connections on a port the ingress holds arrive at the ingress, and
// have to reach the service all the same.
func TestReservedPort_VIPReachesItsService(t *testing.T) {
	dp, port := reservedPortDataplane(t, ModeProduction)
	target := startReplier(t, "service")
	svc := vipService(port, target, "")
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})

	assert.Empty(t, askPort(t, "tcp", port), "before the service registers")
	require.NoError(t, dp.RegisterService(svc))
	assert.Equal(t, "service", askPort(t, "tcp", port))
	// Binding the VIP as well fails on Linux, but not everywhere.
	assert.Len(t, dp.proxy.handoffs.listeners, 1, "the dataplane bound a socket of its own")

	svc.NetworkPolicy = &types.ServiceNetworkPolicy{Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{CIDR: "10.0.0.0/8"}}}}}
	require.NoError(t, dp.RegisterService(svc))
	assert.Empty(t, askPort(t, "tcp", port), "the service's policy was not applied")

	dp.UnregisterService("id-a")
	assert.Empty(t, askPort(t, "tcp", port), "after the service is gone")
	svc.NetworkPolicy = nil
	require.NoError(t, dp.RegisterService(svc))
	assert.Equal(t, "service", askPort(t, "tcp", port), "registered again")
}

func TestTakeConn_ByAddress(t *testing.T) {
	_, services, err := net.ParseCIDR("10.96.0.0/16")
	require.NoError(t, err)
	dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeProduction, ServiceRange: services})
	require.NoError(t, err)
	ln, err := dp.proxy.handoffs.listen(net.IPv4(10, 96, 0, 2).To4(), 80)
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan struct{}, 8)
	go func() {
		for {
			if _, err := ln.Accept(); err != nil {
				return
			}
			accepted <- struct{}{}
		}
	}()

	for _, tc := range []struct {
		name, ip         string
		port             int
		toService, taken bool
	}{
		{name: "a service", ip: "10.96.0.2", port: 80, toService: true, taken: true},
		{name: "a service without this port", ip: "10.96.0.2", port: 443, taken: true},
		{name: "a VIP no service has", ip: "10.96.0.3", port: 80, taken: true},
		{name: "the node's public address", ip: "203.0.113.7", port: 80},
		{name: "the node's IPv6 address", ip: "2001:db8::1", port: 80},
	} {
		// A socket on every address reports IPv4 ones in their IPv6 form.
		for form, ip := range map[string]net.IP{"4 bytes": net.ParseIP(tc.ip).To4(), "16 bytes": net.ParseIP(tc.ip)} {
			if ip == nil {
				continue
			}
			t.Run(tc.name+"/"+form, func(t *testing.T) {
				conn := &addrConn{local: &net.TCPAddr{IP: ip, Port: tc.port}}
				assert.Equal(t, tc.taken, dp.TakeConn(conn))
				assert.Equal(t, tc.taken && !tc.toService, conn.closed.Load(), "closed")
				if tc.toService {
					<-accepted
				}
				assert.Empty(t, accepted)
			})
		}
	}
}

// A service that takes connections and never answers must not hold up the
// ingress, which accepts for both.
func TestReservedPort_StuckServiceDoesNotHoldUpTheIngress(t *testing.T) {
	dp, port := reservedPortDataplane(t, ModeProduction)
	dp.proxy.cfg.DrainTimeout = 20 * time.Millisecond
	stuck, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer stuck.Close()
	target := stuck.Addr().(*net.TCPAddr).Port
	require.NoError(t, dp.RegisterService(vipService(port, target, "")))
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})

	for range 50 {
		conn := dialPort(t, port)
		defer conn.Close()
	}
	start := time.Now()
	conn, err := net.Dial("tcp", net.JoinHostPort("::1", itoa(port)))
	require.NoError(t, err)
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	n, _ := conn.Read(buf)
	assert.Equal(t, "ingress", string(buf[:n]))
	assert.Less(t, time.Since(start), time.Second)
}

// A connection handed over belongs to the service: it is counted once, and
// removing the service waits for it.
func TestReservedPort_DrainsAndCountsLikeItsOwn(t *testing.T) {
	dp, port := reservedPortDataplane(t, ModeProduction)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(conn, conn); _ = conn.Close() }()
		}
	}()
	target := echo.Addr().(*net.TCPAddr).Port
	svc := vipService(port, target, "")
	require.NoError(t, dp.RegisterService(svc))
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})

	conn := dialPort(t, port)
	defer conn.Close()
	ping := func() {
		_, err := conn.Write([]byte("x"))
		require.NoError(t, err)
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Read(make([]byte, 1))
		require.NoError(t, err)
	}
	ping()
	got := scrape(t, dp)
	wantSeries(t, got, apiTotalOK, "1")
	wantSeries(t, got, apiActive, "1")

	removed := make(chan struct{})
	go func() { dp.UnregisterService("id-a"); dp.proxy.draining.Wait(); close(removed) }()
	eventually(t, "new connections are refused", func() bool { return askPort(t, "tcp", port) == "" })
	ping()
	select {
	case <-removed:
		t.Error("removed while a connection was still open")
	default:
	}
	_ = conn.Close()
	select {
	case <-removed:
	case <-time.After(5 * time.Second):
		t.Error("the closed connection still holds up the removal")
	}
}

func TestReservedPort_ResetsConnectionsThatOutlastTheDrain(t *testing.T) {
	dp, port := reservedPortDataplane(t, ModeProduction)
	target, upstreams := startUpstream(t)
	require.NoError(t, dp.RegisterService(vipService(port, target, "")))
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})
	client := dialPort(t, port)
	defer client.Close()
	upstream := <-upstreams
	_, _ = upstream.Write([]byte("half of the download"))
	_, _ = io.ReadFull(client, make([]byte, 4))

	dp.proxy.cfg.DrainTimeout = 100 * time.Millisecond
	dp.UnregisterService("id-a")
	wantReset(t, "client", client)
	wantReset(t, "upstream", upstream)
}

// The ingress only listens on TCP, so UDP gets a socket of its own.
func TestReservedPort_UDP(t *testing.T) {
	for _, mode := range []Mode{ModeProduction, ModeDev} {
		dp, port := reservedPortDataplane(t, mode)
		target := startReplier(t, "service")
		require.NoError(t, dp.RegisterService(vipService(port, target, "udp")))
		dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})
		assert.Equal(t, "service", askPort(t, "udp", port), mode)
	}
}

// In dev mode the ingress and every service share 127.0.0.1, so a service
// must not take the ingress's own traffic.
func TestReservedPort_DevMode(t *testing.T) {
	dp, port := reservedPortDataplane(t, ModeDev)
	require.NoError(t, dp.RegisterService(vipService(port, 1234, "")))
	assert.Empty(t, dp.proxy.Snapshot())
	assert.Equal(t, "ingress", askPort(t, "tcp", port))
}

// Every connection is either accepted or refused, even if the listener closes
// as it arrives.
func TestHandoff_CloseWhileDelivering(t *testing.T) {
	var h handoffs
	addr := &net.TCPAddr{IP: net.IPv4(10, 96, 0, 2), Port: 80}
	for range 200 {
		ln, err := h.listen(addr.IP, addr.Port)
		require.NoError(t, err)
		_, err = h.listen(addr.IP, addr.Port)
		require.Error(t, err, "two listeners on one address")

		var accepted, taken int
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				if _, err := ln.Accept(); err != nil {
					return
				}
				accepted++
			}
		})
		wg.Go(func() {
			for h.deliver(&addrConn{local: addr}) {
				taken++
			}
		})
		time.Sleep(50 * time.Microsecond)
		require.NoError(t, ln.Close())
		wg.Wait()
		require.Equal(t, accepted, taken)
	}
}

type addrConn struct {
	net.Conn
	local  *net.TCPAddr
	closed atomic.Bool
}

func (c *addrConn) LocalAddr() net.Addr { return c.local }
func (c *addrConn) Close() error        { c.closed.Store(true); return nil }

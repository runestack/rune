package dataplane

import (
	"context"
	"net"
	"sync"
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

func reservedPortDataplane(t *testing.T, mode Mode) (dp *Subsystem, port int) {
	t.Helper()
	dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: mode, Node: StaticNodeID("nodeA")})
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

	assert.Equal(t, "ingress", askPort(t, "tcp", port), "before the service registers")
	require.NoError(t, dp.RegisterService(svc))
	assert.Equal(t, "service", askPort(t, "tcp", port))

	svc.NetworkPolicy = &types.ServiceNetworkPolicy{Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{CIDR: "10.0.0.0/8"}}}}}
	require.NoError(t, dp.RegisterService(svc))
	assert.Empty(t, askPort(t, "tcp", port), "the service's policy was not applied")

	dp.UnregisterService("id-a")
	assert.Equal(t, "ingress", askPort(t, "tcp", port), "after the service is gone")
	svc.NetworkPolicy = nil
	require.NoError(t, dp.RegisterService(svc))
	assert.Equal(t, "service", askPort(t, "tcp", port), "registered again")
}

// Only the VIP's own connections are the dataplane's to take.
func TestReservedPort_OtherAddressesStayWithTheIngress(t *testing.T) {
	dp, port := reservedPortDataplane(t, ModeProduction)
	svc := vipService(port, 1234, "")
	svc.Discovery.VIP = "127.0.0.2"
	require.NoError(t, dp.RegisterService(svc))
	assert.Equal(t, "ingress", askPort(t, "tcp", port))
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
			for h.deliver(addrConn{addr}) {
				taken++
			}
		})
		time.Sleep(50 * time.Microsecond)
		require.NoError(t, ln.Close())
		wg.Wait()
		require.Equal(t, accepted, taken)
	}
}

type addrConn struct{ local *net.TCPAddr }

func (c addrConn) LocalAddr() net.Addr            { return c.local }
func (addrConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (addrConn) Read([]byte) (int, error)         { return 0, net.ErrClosed }
func (addrConn) Write([]byte) (int, error)        { return 0, net.ErrClosed }
func (addrConn) Close() error                     { return nil }
func (addrConn) SetDeadline(time.Time) error      { return nil }
func (addrConn) SetReadDeadline(time.Time) error  { return nil }
func (addrConn) SetWriteDeadline(time.Time) error { return nil }

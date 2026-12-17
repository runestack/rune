package dataplane

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// drainFixture is a service on VIP 127.0.0.1 with one open connection.
type drainFixture struct {
	dp   *Subsystem
	host *fakeVIPHost
	svc  *types.Service
	conn net.Conn
}

func newDrainFixture(t *testing.T) *drainFixture {
	t.Helper()
	// Not started: production mode would set up nftables.
	dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeProduction, Node: StaticNodeID("nodeA")})
	require.NoError(t, err)
	dp.markFresh()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		dp.proxy.Shutdown(ctx)
	})
	f := &drainFixture{dp: dp, host: &fakeVIPHost{refs: map[string]int{}}}
	dp.vipHost = f.host

	target := startEcho(t).Port
	f.svc = metricsService("id-a", "api", "prod", mustFreePort(t), target, "127.0.0.0/8")
	f.svc.Discovery = &types.ServiceDiscovery{VIP: "127.0.0.1"}
	f.update(f.svc)
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})
	f.conn = dialPort(t, f.svc.Ports[0].Port)
	f.echo(t)
	return f
}

func (f *drainFixture) update(svc *types.Service) {
	f.dp.handleServiceWatchEvent(context.Background(), store.WatchEvent{Type: store.WatchEventUpdated, Resource: svc})
}

func (f *drainFixture) echo(t *testing.T) {
	t.Helper()
	_, err := f.conn.Write([]byte("hi"))
	require.NoError(t, err)
	_ = f.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = io.ReadFull(f.conn, make([]byte, 2))
	require.NoError(t, err)
}

// One service's open connections must not delay another's policy.
func TestDrain_DoesNotHoldUpOtherServices(t *testing.T) {
	newPort := mustFreePort(t)
	for name, change := range map[string]func(*types.Service){
		"deleted":       func(s *types.Service) { s.Status = types.ServiceStatusDeleted },
		"ports removed": func(s *types.Service) { s.Ports = nil },
		"port changed": func(s *types.Service) {
			s.Ports = []types.ServicePort{{Name: "http", Port: newPort, TargetPort: s.Ports[0].TargetPort}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrainFixture(t)
			next := *f.svc
			change(&next)

			start := time.Now()
			f.update(&next)
			other := metricsService("id-b", "db", "prod", mustFreePort(t), 1234, "10.0.0.0/8")
			other.Discovery = &types.ServiceDiscovery{VIP: "127.0.0.1"}
			f.update(other)
			assert.NotNil(t, f.dp.PolicyFor("id-b"))
			assert.Less(t, time.Since(start), 2*time.Second)

			if c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(f.svc.Ports[0].Port))); err == nil {
				_ = c.Close()
				t.Error("the closed port still accepts connections")
			}
			f.echo(t)
		})
	}
}

// The VIP has to stay on loopback for as long as connections use it.
func TestDrain_HoldsTheVIP(t *testing.T) {
	f := newDrainFixture(t)
	deleted := *f.svc
	deleted.Status = types.ServiceStatusDeleted
	f.update(&deleted)
	assert.Equal(t, 1, f.host.users("127.0.0.1"), "while a connection is open")

	f.update(f.svc) // a rollback can bring the service back mid-drain
	assert.Equal(t, 2, f.host.users("127.0.0.1"), "the drain and the service")

	require.NoError(t, f.conn.Close())
	f.dp.proxy.draining.Wait()
	assert.Equal(t, 1, f.host.users("127.0.0.1"), "once the drain is over")
	f.conn = dialPort(t, f.svc.Ports[0].Port)
	f.echo(t)
}

// Stopping the agent waits for drains already under way, up to its deadline.
func TestShutdown_WaitsForEarlierDrains(t *testing.T) {
	shutdown := func(f *drainFixture, timeout time.Duration) time.Duration {
		deleted := *f.svc
		deleted.Status = types.ServiceStatusDeleted
		f.update(&deleted)
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		start := time.Now()
		f.dp.proxy.Shutdown(ctx)
		return time.Since(start)
	}

	t.Run("cuts the ones that outlast it", func(t *testing.T) {
		f := newDrainFixture(t)
		took := shutdown(f, 300*time.Millisecond)
		assert.GreaterOrEqual(t, took, 250*time.Millisecond, "returned with a connection open")
		assert.Less(t, took, 5*time.Second, "outlasted its deadline")
		assert.Zero(t, f.host.users("127.0.0.1"), "the VIP is left on the node")
		wantReset(t, "client", f.conn)
	})

	t.Run("returns once they finish", func(t *testing.T) {
		f := newDrainFixture(t)
		time.AfterFunc(200*time.Millisecond, func() { _ = f.conn.Close() })
		assert.Less(t, shutdown(f, 20*time.Second), 5*time.Second)
		assert.Zero(t, f.host.users("127.0.0.1"))
	})
}

// A service's policy can go as soon as its listener has closed. A connection
// accepted just before that must not be let in for want of one.
func TestClose_DropsAConnectionStillBeingChecked(t *testing.T) {
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeDev, Node: StaticNodeID("nodeA")})
			require.NoError(t, err)
			dp.markFresh()
			checking, goOn := make(chan struct{}), make(chan struct{})
			dp.proxy.eval = func(string, net.IP, net.IP, int, string) policy.Result {
				close(checking)
				<-goOn
				return policy.Result{Decision: policy.DecisionAllow}
			}
			upstream := startCounter(t, "in")
			port := mustFreePort(t)
			require.NoError(t, dp.RegisterService(&types.Service{
				ID: "id-a", Name: "api", Namespace: "prod",
				Ports:     []types.ServicePort{{Name: "p", Port: port, TargetPort: upstream.port, Protocol: proto}},
				Discovery: &types.ServiceDiscovery{VIP: "ignored"},
			}))
			dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: upstream.port, Healthy: true}})

			conn, err := net.Dial(proto, net.JoinHostPort("127.0.0.1", itoa(port)))
			require.NoError(t, err)
			defer conn.Close()
			_, _ = conn.Write([]byte("?"))
			<-checking
			dp.UnregisterService("id-a")
			close(goOn)
			dp.proxy.draining.Wait()
			assert.Zero(t, upstream.reached.Load(), "the connection reached the service")
		})
	}
}

// counter counts what reaches it over TCP and UDP on one port.
type counter struct {
	port    int
	reached atomic.Int64
}

func startCounter(t *testing.T, reply string) *counter {
	t.Helper()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	r := &counter{port: tcp.Addr().(*net.TCPAddr).Port}
	udp, err := net.ListenPacket("udp", tcp.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tcp.Close(); _ = udp.Close() })
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			r.reached.Add(1)
			_, _ = conn.Write([]byte(reply))
			_ = conn.Close()
		}
	}()
	go func() {
		buf := make([]byte, 64)
		for {
			_, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			r.reached.Add(1)
			_, _ = udp.WriteTo([]byte(reply), from)
		}
	}()
	return r
}

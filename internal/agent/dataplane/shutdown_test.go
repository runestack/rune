package dataplane

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// countingVIPHost counts the VIPs on loopback.
type countingVIPHost struct {
	held     atomic.Int32
	onRemove func()
}

func (h *countingVIPHost) holdRange() error { return nil }
func (h *countingVIPHost) add(net.IP) error { h.held.Add(1); return nil }
func (h *countingVIPHost) remove(net.IP) {
	if h.onRemove != nil {
		h.onRemove()
	}
	h.held.Add(-1)
}

// startWithOpenConnection returns a production-mode dataplane serving one VIP,
// and a connection through it.
func startWithOpenConnection(t *testing.T) (*Subsystem, *countingVIPHost, net.Conn) {
	t.Helper()
	target := startEcho(t).Port
	dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeProduction, Node: StaticNodeID("nodeA")})
	if err != nil {
		t.Fatal(err)
	}
	host := &countingVIPHost{}
	dp.vipHost = host
	if err := dp.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	svc := metricsService("id-a", "api", "prod", mustFreePort(t), target, "127.0.0.0/8")
	svc.Discovery = &types.ServiceDiscovery{VIP: "127.0.0.1"}
	if err := dp.registerServiceDataplane(svc); err != nil {
		t.Fatal(err)
	}
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})
	conn := dialPort(t, svc.Ports[0].Port)
	ping(t, conn)
	return dp, host, conn
}

func ping(t *testing.T, conn net.Conn) {
	t.Helper()
	_, _ = conn.Write([]byte("x"))
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatalf("the connection was cut: %v", err)
	}
}

func wantStopped(t *testing.T, stopped <-chan struct{}, host *countingVIPHost) {
	t.Helper()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("still stopping")
	}
	if n := host.held.Load(); n != 0 {
		t.Errorf("%d VIPs left on loopback", n)
	}
}

func stopWithin(dp *Subsystem, budget time.Duration) <-chan struct{} {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		_ = dp.Stop(ctx)
	}()
	return stopped
}

// Without its VIP on loopback, a connection gets no more packets.
func TestStop_KeepsVIPsUntilConnectionsFinish(t *testing.T) {
	dp, host, conn := startWithOpenConnection(t)
	stopped := stopWithin(dp, 10*time.Second)
	eventually(t, "the listener closes", func() bool { return len(dp.proxy.Snapshot()) == 0 })
	ping(t, conn)
	if host.held.Load() != 1 {
		t.Error("the VIP went before its connection finished")
	}
	_ = conn.Close()
	wantStopped(t, stopped, host)
}

// The reset can't reach the client once the VIP is gone.
func TestStop_ResetsConnectionsThatOutlastItBeforeRemovingVIPs(t *testing.T) {
	dp, host, conn := startWithOpenConnection(t)
	var ln *listener
	for _, ln = range dp.proxy.listeners {
	}
	host.onRemove = func() {
		if n := ln.activeConns(); n != 0 {
			t.Errorf("the VIP went with %d connections open", n)
		}
	}
	wantStopped(t, stopWithin(dp, 200*time.Millisecond), host)
	wantReset(t, "client", conn)
}

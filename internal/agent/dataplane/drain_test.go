package dataplane

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// startUpstream accepts connections and hands them over.
func startUpstream(t *testing.T) (int, <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conns := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, conns
}

func startDraining(t *testing.T, target int, drain time.Duration) (*Subsystem, *types.Service) {
	t.Helper()
	dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeDev, Node: StaticNodeID("nodeA"), DrainTimeout: drain})
	if err != nil {
		t.Fatal(err)
	}
	if err := dp.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dp.Stop(context.Background()) })
	svc := metricsService("id-a", "api", "prod", mustFreePort(t), target, "127.0.0.0/8")
	if err := dp.registerServiceDataplane(svc); err != nil {
		t.Fatal(err)
	}
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: target, Healthy: true}})
	return dp, svc
}

// wantReset fails on a clean close: to a client in the middle of a download,
// that looks like the end of it.
func wantReset(t *testing.T, who string, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.Copy(io.Discard, c); !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("%s: got %v, want a reset", who, err)
	}
}

func TestDrain_ResetsConnectionsThatOutlastIt(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, 100*time.Millisecond)
	client := dialPort(t, svc.Ports[0].Port)
	upstream := <-upstreams
	_, _ = upstream.Write([]byte("half of the download"))
	_, _ = io.ReadFull(client, make([]byte, 4))

	ln := dp.proxy.listeners[listenerKey{serviceID: "id-a", port: svc.Ports[0].Port, protocol: "tcp"}]
	dp.UnregisterService("id-a")
	dp.proxy.draining.Wait()
	if n := ln.activeConns(); n != 0 {
		t.Errorf("%d connections still open after the drain", n)
	}
	wantReset(t, "client", client)
	wantReset(t, "upstream", upstream)
}

func TestDrain_LeavesConnectionsAloneUntilItRunsOut(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, 10*time.Second)
	client := dialPort(t, svc.Ports[0].Port)
	upstream := <-upstreams

	var done atomic.Bool
	dp.UnregisterService("id-a")
	go func() { dp.proxy.draining.Wait(); done.Store(true) }()
	time.Sleep(200 * time.Millisecond)
	_, _ = upstream.Write([]byte("all of it"))
	_ = upstream.Close()
	got, err := io.ReadAll(client)
	if err != nil || string(got) != "all of it" {
		t.Errorf("got %q, %v", got, err)
	}
	_ = client.Close()
	eventually(t, "the drain ends early", done.Load)
}

// The client has stopped reading, so the proxy is blocked sending to it.
func TestDrain_ResetsABlockedDownload(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, 300*time.Millisecond)
	client := dialPort(t, svc.Ports[0].Port)
	upstream := <-upstreams
	sent := make(chan error, 1)
	go func() {
		var err error
		for buf := make([]byte, 64*1024); err == nil; {
			_, err = upstream.Write(buf)
		}
		sent <- err
	}()
	time.Sleep(100 * time.Millisecond)
	dp.UnregisterService("id-a")
	dp.proxy.draining.Wait()
	wantReset(t, "client", client)
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Error("the upstream is still sending")
	}
}

func TestDrain_DoesNotWaitForUDPReplies(t *testing.T) {
	silent, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	dp, svc := startDraining(t, 1, 50*time.Millisecond)
	udp := *svc
	udp.ID = "id-u"
	udp.Ports = []types.ServicePort{{Port: mustFreePort(t), TargetPort: silent.LocalAddr().(*net.UDPAddr).Port, Protocol: "udp"}}
	if err := dp.registerServiceDataplane(&udp); err != nil {
		t.Fatal(err)
	}
	dp.cache.Set("id-u", []types.Endpoint{{IP: "127.0.0.1", Healthy: true}})
	c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(udp.Ports[0].Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("x"))
	_ = silent.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := silent.ReadFrom(make([]byte, 1)); err != nil {
		t.Fatalf("the datagram didn't arrive: %v", err)
	}
	start := time.Now()
	dp.UnregisterService("id-u")
	dp.proxy.draining.Wait()
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s", took)
	}
}

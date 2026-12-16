package dataplane

import (
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// startReplier answers every TCP connection and UDP datagram on one port
// with reply.
func startReplier(t *testing.T, reply string) int {
	t.Helper()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := tcp.Addr().(*net.TCPAddr).Port
	udp, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close(); _ = udp.Close() })
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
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
			_, _ = udp.WriteTo([]byte(reply), from)
		}
	}()
	return port
}

// askPort sends a message to a local port and returns the reply, if any.
func askPort(t *testing.T, proto string, port int) string {
	t.Helper()
	conn, err := net.Dial(proto, net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		t.Error(err)
		return ""
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("?"))
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	return string(buf[:n])
}

// An update that changes where a port's traffic goes, but not the port, has
// to reach the listener already open on it.
func TestRegister_UpdatesAnOpenListener(t *testing.T) {
	first, second := startReplier(t, "first"), startReplier(t, "second")
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			dp := startDataplane(t)
			port := mustFreePort(t)
			register := func(targetPort int, locality string) {
				if err := dp.RegisterService(&types.Service{
					ID: "id-a", Name: "api", Namespace: "prod",
					Ports:     []types.ServicePort{{Name: "p", Port: port, TargetPort: targetPort, Protocol: proto}},
					Discovery: &types.ServiceDiscovery{VIP: "ignored", LocalityPreference: locality},
				}); err != nil {
					t.Fatal(err)
				}
			}
			register(first, "")
			publishEndpoint(t, dp, "id-a", "127.0.0.1", first)
			if !waitForCache(dp, "id-a", 1, 2*time.Second) {
				t.Fatal("no endpoints")
			}
			if got := askPort(t, proto, port); got != "first" {
				t.Fatalf("reply %q, want first", got)
			}
			register(second, "")
			if got := askPort(t, proto, port); got != "second" {
				t.Errorf("after the targetPort changed: reply %q, want second", got)
			}
			// The endpoint isn't marked as being on this node.
			register(second, LocalityLocalOnly)
			if got := askPort(t, proto, port); got != "" {
				t.Errorf("after localityPreference became local-only: reply %q, want none", got)
			}
		})
	}
}

// During a rollout each instance is reached on the port it was created with.
func TestListener_DialsEachInstancesOwnPort(t *testing.T) {
	older, newer := startReplier(t, "old"), startReplier(t, "new")
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			dp := startDataplane(t)
			port := mustFreePort(t)
			spec := types.ServicePort{Name: "p", Port: port, TargetPort: newer, Protocol: proto}
			created := spec
			created.TargetPort = older
			if err := dp.RegisterService(&types.Service{
				ID: "id-a", Name: "api", Namespace: "prod", Ports: []types.ServicePort{spec},
				Discovery: &types.ServiceDiscovery{VIP: "ignored"},
			}); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				want string
				own  []types.ServicePort
			}{{"old", []types.ServicePort{created}}, {"new", []types.ServicePort{spec}}, {"new", nil}} {
				dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Port: newer, Healthy: true, Ports: tc.own}})
				if got := askPort(t, proto, port); got != tc.want {
					t.Errorf("instance created with %v: reply %q, want %q", tc.own, got, tc.want)
				}
			}
		})
	}
}

func TestRegister_FirstOfTwoPortsWithOneNumber(t *testing.T) {
	dp := startDataplane(t)
	port := mustFreePort(t)
	for range 2 { // opening the listener, then updating it
		if err := dp.RegisterService(&types.Service{
			ID: "id-a", Name: "api", Namespace: "prod",
			Ports:     []types.ServicePort{{Name: "a", Port: port, TargetPort: 1111}, {Name: "b", Port: port, TargetPort: 2222}},
			Discovery: &types.ServiceDiscovery{VIP: "ignored"},
		}); err != nil {
			t.Fatal(err)
		}
		if got := dp.proxy.Snapshot(); len(got) != 1 || got[0].TargetPort != 1111 {
			t.Errorf("listeners %+v, want one for port 1111", got)
		}
	}
}

// Run with -race: connections choose their endpoints at the same time.
func TestListener_ConcurrentConnectionsShareTheEndpoints(t *testing.T) {
	a, b := startReplier(t, "a"), startReplier(t, "b")
	dp := startDataplane(t)
	port := mustFreePort(t)
	if err := dp.RegisterService(&types.Service{
		ID: "id-a", Name: "api", Namespace: "prod",
		Ports:     []types.ServicePort{{Name: "p", Port: port}},
		Discovery: &types.ServiceDiscovery{VIP: "ignored"},
	}); err != nil {
		t.Fatal(err)
	}
	endpoint := func(target int) types.Endpoint {
		return types.Endpoint{IP: "127.0.0.1", Healthy: true, Ports: []types.ServicePort{{Name: "p", Port: port, TargetPort: target}}}
	}
	dp.cache.Set("id-a", []types.Endpoint{endpoint(a), endpoint(b)})

	replies := make(chan string, 60)
	for range cap(replies) {
		go func() { replies <- askPort(t, "tcp", port) }()
	}
	got := map[string]int{}
	for range cap(replies) {
		got[<-replies]++
	}
	if got["a"] == 0 || got["b"] == 0 || got["a"]+got["b"] != cap(replies) {
		t.Errorf("replies %v, want %d split between a and b", got, cap(replies))
	}
}

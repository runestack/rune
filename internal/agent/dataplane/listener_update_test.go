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
		t.Fatal(err)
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

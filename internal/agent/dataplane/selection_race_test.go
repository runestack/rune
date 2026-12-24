package dataplane

import (
	"io"
	"net"
	"sync"
	"testing"

	"github.com/runestack/rune/pkg/types"
)

// Run with -race: a listener's connections choose endpoints at the same time.
func TestProxy_ConcurrentConnectionsShareTheEndpoints(t *testing.T) {
	dp := startDataplane(t)
	port := mustFreePort(t)
	if err := dp.RegisterService(&types.Service{
		ID: "id-a", Name: "api", Namespace: "prod",
		Ports:     []types.ServicePort{{Name: "p", Port: port, TargetPort: mustFreePort(t)}},
		Discovery: &types.ServiceDiscovery{VIP: "ignored"},
	}); err != nil {
		t.Fatal(err)
	}
	// Nothing listens there: choosing is what matters, not reaching one.
	dp.cache.Set("id-a", []types.Endpoint{{IP: "127.0.0.1", Healthy: true}, {IP: "127.0.0.1", Healthy: true}})

	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port)))
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.ReadAll(conn) // until the proxy closes it
			_ = conn.Close()
		})
	}
	wg.Wait()
}

func TestSelectEndpoint_SpreadsConnections(t *testing.T) {
	eps := []types.Endpoint{{IP: "10.0.0.1"}, {IP: "10.0.0.2"}}
	got := map[string]int{}
	for range 200 {
		ep, _ := selectEndpoint(eps, LocalityNone, "")
		got[ep.IP]++
	}
	if len(got) != 2 {
		t.Errorf("chose %v, want both endpoints", got)
	}
}

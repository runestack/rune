package dataplane

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/networking/endpoints"
	"github.com/runestack/rune/pkg/types"
)

const stallLimit = 500 * time.Millisecond

func here(port int) []types.Endpoint {
	return []types.Endpoint{{InstanceID: "i-1", IP: "127.0.0.1", Port: port, Healthy: true}}
}

func startStalling(t *testing.T) (dp *Subsystem, port int, client, upstream net.Conn) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("only Linux limits connections that stand still")
	}
	port, upstreams := startUpstream(t)
	dp, svc := startDraining(t, port, stallLimit)
	setEndpoints(dp, here(port))
	client = dialPort(t, svc.Ports[0].Port)
	upstream = <-upstreams
	t.Cleanup(func() { _ = client.Close(); _ = upstream.Close() })
	return dp, port, client, upstream
}

func setEndpoints(dp *Subsystem, eps []types.Endpoint) {
	dp.cache.Set("id-a", eps)
	dp.endpointsChanged("id-a")
}

func openConns(dp *Subsystem) int {
	w := dp.proxy.withdrawals
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.conns["id-a"])
}

// fill sends until the receiver has stopped taking any of it.
func fill(c net.Conn) {
	_ = c.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	for buf, err := make([]byte, 64<<10), error(nil); err == nil; {
		_, err = c.Write(buf)
	}
	_ = c.SetWriteDeadline(time.Time{})
}

func staysOpen(t *testing.T, dp *Subsystem) {
	t.Helper()
	time.Sleep(6 * stallLimit)
	if openConns(dp) != 1 {
		t.Error("the connection was closed")
	}
}

func TestWithdrawn_EndsAConnectionThatStandsStill(t *testing.T) {
	t.Run("download", func(t *testing.T) {
		dp, _, _, upstream := startStalling(t)
		fill(upstream)
		staysOpen(t, dp)
		setEndpoints(dp, nil)
		eventually(t, "the download to end", func() bool { return openConns(dp) == 0 })
	})
	t.Run("upload", func(t *testing.T) {
		dp, _, client, _ := startStalling(t)
		fill(client)
		setEndpoints(dp, nil)
		eventually(t, "the upload to end", func() bool { return openConns(dp) == 0 })
	})
	t.Run("service has no endpoints record", func(t *testing.T) {
		dp, _, _, upstream := startStalling(t)
		fill(upstream)
		dp.cache.Delete("id-a")
		dp.endpointsChanged("id-a")
		eventually(t, "the download to end", func() bool { return openConns(dp) == 0 })
	})
}

// An instance that is being stopped may still finish what it serves.
func TestWithdrawn_LeavesOtherConnectionsAlone(t *testing.T) {
	t.Run("slow download", func(t *testing.T) {
		dp, _, client, upstream := startStalling(t)
		setEndpoints(dp, nil)
		const size = 4 << 20
		go func() {
			_, _ = upstream.Write(make([]byte, size))
			_ = upstream.Close()
		}()
		got, buf := 0, make([]byte, 128<<10)
		for {
			n, err := client.Read(buf)
			got += n
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("after %d bytes: %v", got, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if got != size {
			t.Errorf("got %d of %d bytes", got, size)
		}
	})
	t.Run("idle", func(t *testing.T) {
		dp, _, _, _ := startStalling(t)
		setEndpoints(dp, nil)
		staysOpen(t, dp)
	})
	t.Run("instance came back", func(t *testing.T) {
		dp, port, _, upstream := startStalling(t)
		setEndpoints(dp, nil)
		setEndpoints(dp, here(port))
		fill(upstream)
		staysOpen(t, dp)
	})
	t.Run("instance still listed, but unhealthy", func(t *testing.T) {
		dp, port, _, upstream := startStalling(t)
		eps := here(port)
		eps[0].Healthy = false
		setEndpoints(dp, eps)
		fill(upstream)
		staysOpen(t, dp)
	})
}

func TestWithdrawals_LimitsOnlyWhatLeft(t *testing.T) {
	cache := NewCache()
	w := newWithdrawals(cache, time.Second)
	one, two := types.Endpoint{InstanceID: "i-1", IP: "10.0.0.1"}, types.Endpoint{InstanceID: "i-2", IP: "10.0.0.2"}
	limited := func(serviceID string) map[string]bool {
		got := map[string]bool{}
		for c := range w.conns[serviceID] {
			got[c.instanceID] = c.limited
		}
		return got
	}
	set := func(eps ...types.Endpoint) { cache.Set("s", eps); w.endpointsChanged("s") }
	set(one, two)
	cache.Set("other", []types.Endpoint{one})
	doneOne, doneTwo, doneOther := w.track("s", nil, nil, one), w.track("s", nil, nil, two), w.track("other", nil, nil, one)

	set(two)
	if got := limited("s"); !got["i-1"] || got["i-2"] {
		t.Errorf("after i-1 left: %v", got)
	}
	if limited("other")["i-1"] {
		t.Error("another service's connection is limited")
	}
	// The same instance in a new container has a new address.
	set(types.Endpoint{InstanceID: "i-1", IP: "10.0.0.9"}, two)
	if !limited("s")["i-1"] {
		t.Error("a connection to the old container isn't limited")
	}
	set(one, two)
	if limited("s")["i-1"] {
		t.Error("still limited after i-1 came back")
	}
	set(one)
	late := w.track("s", nil, nil, two)
	for c := range w.conns["s"] {
		if c.instanceID == "i-2" && !c.limited {
			t.Error("a connection made as the instance left isn't limited")
		}
	}
	for _, done := range []func(){doneOne, doneTwo, doneOther, late} {
		done()
	}
	if len(w.conns) != 0 {
		t.Errorf("closed connections are still tracked: %v", w.conns)
	}
}

func TestWithdrawals_FollowPublishedEndpoints(t *testing.T) {
	dp := startDataplane(t)
	publisher := endpoints.NewPublisher(dp.cfg.OrderedLog)
	ep, w := here(1)[0], dp.proxy.withdrawals
	publish := func(eps ...types.Endpoint) {
		t.Helper()
		if err := publisher.Update(context.Background(), "id-a", eps); err != nil {
			t.Fatal(err)
		}
	}
	limitedIs := func(want bool) func() bool {
		return func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			for c := range w.conns["id-a"] {
				return c.limited == want
			}
			return false
		}
	}
	defer w.track("id-a", nil, nil, ep)()
	publish(ep)
	eventually(t, "the limit to be lifted", limitedIs(false))
	publish()
	eventually(t, "the limit once the instance left", limitedIs(true))
	publish(ep)
	eventually(t, "the limit to be lifted again", limitedIs(false))
	if err := publisher.Delete(context.Background(), "id-a"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the limit once the last instance left", limitedIs(true))
}

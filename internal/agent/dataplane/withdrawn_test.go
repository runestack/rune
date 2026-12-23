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
	dp, svc := startDraining(t, port, time.Minute)
	dp.proxy.withdrawals.limit = func(string) time.Duration { return stallLimit }
	dp.proxy.withdrawals.every = stallLimit / 20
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
	// Not before the limit, counted from when the instance left, and not much
	// later.
	ends := func(t *testing.T, dp *Subsystem, leave func()) {
		t.Helper()
		staysOpen(t, dp)
		left := time.Now()
		leave()
		eventually(t, "the connection to end", func() bool { return openConns(dp) == 0 })
		if took := time.Since(left); took < stallLimit || took > 3*stallLimit {
			t.Errorf("ended after %s, want %s", took, stallLimit)
		}
	}
	t.Run("download", func(t *testing.T) {
		dp, _, client, upstream := startStalling(t)
		fill(upstream)
		ends(t, dp, func() { setEndpoints(dp, nil) })
		wantReset(t, "client", client) // once it reads again
	})
	t.Run("upload", func(t *testing.T) {
		dp, _, client, _ := startStalling(t)
		fill(client)
		ends(t, dp, func() { setEndpoints(dp, nil) })
	})
	t.Run("service has no endpoints record", func(t *testing.T) {
		dp, _, _, upstream := startStalling(t)
		fill(upstream)
		ends(t, dp, func() {
			dp.cache.Delete("id-a")
			dp.endpointsChanged("id-a")
		})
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
	t.Run("a download that stands still while the client sends", func(t *testing.T) {
		dp, _, client, upstream := startStalling(t)
		fill(upstream)
		go func() { _, _ = io.Copy(io.Discard, upstream) }()
		setEndpoints(dp, nil)
		for range 60 {
			if _, err := client.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			time.Sleep(stallLimit / 10)
		}
	})
	t.Run("instance away for a moment", func(t *testing.T) {
		dp, port, _, upstream := startStalling(t)
		fill(upstream)
		staysOpen(t, dp) // it already stands still for longer than the limit
		for range 5 {
			setEndpoints(dp, nil)
			time.Sleep(stallLimit / 4)
			setEndpoints(dp, here(port))
		}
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
	w := newWithdrawals(cache, func(string) time.Duration { return time.Hour })
	one, two := types.Endpoint{InstanceID: "i-1", IP: "10.0.0.1"}, types.Endpoint{InstanceID: "i-2", IP: "10.0.0.2"}
	limited := func(serviceID string) map[string]bool {
		got := map[string]bool{}
		for c := range w.conns[serviceID] {
			got[c.instanceID] = c.check != nil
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
		if c.instanceID == "i-2" && c.check == nil {
			t.Error("a connection made as the instance left isn't limited")
		}
	}
	var conns []*openConn
	for c := range w.conns["s"] {
		conns = append(conns, c)
	}
	for _, done := range []func(){doneOne, doneTwo, doneOther, late} {
		done()
	}
	for _, c := range conns {
		if c.check != nil {
			t.Errorf("a closed connection to %s is still checked", c.instanceID)
		}
	}
	if len(w.conns) != 0 {
		t.Errorf("closed connections are still tracked: %v", w.conns)
	}
}

func TestWithdrawals_Limit(t *testing.T) {
	dp, svc := startDraining(t, 1, time.Second)
	limit := dp.proxy.withdrawals.limit
	for drain, want := range map[int]time.Duration{0: minStandstill, 150: minStandstill, 3600: time.Hour} {
		updated := *svc
		updated.DrainSeconds = &drain
		if err := dp.registerServiceDataplane(&updated); err != nil {
			t.Fatal(err)
		}
		if got := limit(svc.ID); got != want {
			t.Errorf("drainSeconds %d: got %s, want %s", drain, got, want)
		}
	}
	if got := limit("gone"); got != minStandstill {
		t.Errorf("an unknown service: got %s", got)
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
				return (c.check != nil) == want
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

//go:build linux

package dataplane

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func shortIdleAtStop(t *testing.T, d time.Duration) {
	old := idleAtStop
	idleAtStop = d
	t.Cleanup(func() { idleAtStop = old })
}

// keepTalking sends a byte and reads it back every few milliseconds until
// stop closes, and reports the first failure.
func keepTalking(conn net.Conn, stop <-chan struct{}) <-chan error {
	failed := make(chan error, 1)
	go func() {
		defer close(failed)
		buf := make([]byte, 1)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := conn.Write(buf); err != nil {
				failed <- err
				return
			}
			if _, err := conn.Read(buf); err != nil {
				failed <- err
				return
			}
		}
	}()
	return failed
}

// A connection kept idle in a pool must not hold up the stop; one carrying
// data gets the whole drain.
func TestStop_ClosesIdleConnectionsOnly(t *testing.T) {
	shortIdleAtStop(t, 300*time.Millisecond)
	dp, host, idle := startWithOpenConnection(t)
	busy := dialPort(t, dp.proxy.Snapshot()[0].Port)
	ping(t, busy)
	quiet := make(chan struct{})
	failed := keepTalking(busy, quiet)

	stopped := stopWithin(dp, 10*time.Second)
	wantReset(t, "idle", idle)
	time.Sleep(3 * idleAtStop)
	close(quiet)
	if err := <-failed; err != nil {
		t.Fatalf("the busy connection was cut: %v", err)
	}
	select {
	case <-stopped:
		t.Fatal("stopped while a connection was carrying data")
	default:
	}
	_ = busy.Close()
	wantStopped(t, stopped, host)
}

// A download carries data one way only, and its client may stop reading for a
// while. Both keep the whole drain.
func TestStop_KeepsDownloads(t *testing.T) {
	for name, slowReader := range map[string]bool{"the client sends nothing": false, "the client stopped reading": true} {
		t.Run(name, func(t *testing.T) {
			shortIdleAtStop(t, 300*time.Millisecond)
			target, upstreams := startUpstream(t)
			dp, svc := startDraining(t, target, 10*time.Second)
			client := dialPort(t, svc.Ports[0].Port)
			if slowReader {
				_ = client.(*net.TCPConn).SetReadBuffer(4096)
			}
			up := <-upstreams
			go func() {
				for {
					if _, err := up.Write(make([]byte, 1024)); err != nil {
						return
					}
					if !slowReader {
						time.Sleep(20 * time.Millisecond)
					}
				}
			}()
			time.Sleep(3 * idleAtStop) // the client sends nothing all along
			stopped := stopWithin(dp, 10*time.Second)
			time.Sleep(3 * idleAtStop)
			select {
			case <-stopped:
				t.Fatal("stopped in the middle of a download")
			default:
			}
			if !slowReader {
				_ = client.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := client.Read(make([]byte, 1024)); err != nil {
					t.Fatalf("the download was cut: %v", err)
				}
			}
			_ = client.Close()
			_ = up.Close()
			<-stopped
		})
	}
}

// A client that sent a request and waits for its answer, such as a slow query,
// looks idle too, but it spoke last. Right after an answer, as a query does
// after BEGIN, both often fall within one tick of the kernel's clock.
func TestStop_WaitsForSlowAnswers(t *testing.T) {
	for name, earlier := range map[string]time.Duration{"the first request": -1, "a while after an answer": 900 * time.Millisecond, "right after an answer": 0} {
		t.Run(name, func(t *testing.T) {
			shortIdleAtStop(t, 300*time.Millisecond)
			target, upstreams := startUpstream(t)
			dp, svc := startDraining(t, target, 10*time.Second)
			client := dialPort(t, svc.Ports[0].Port)
			up := <-upstreams
			ask := func(answer bool) {
				_, _ = client.Write([]byte("query"))
				_ = up.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, err := up.Read(make([]byte, 5))
				require.NoError(t, err)
				if answer {
					_, _ = up.Write([]byte("answer"))
					_, err = client.Read(make([]byte, 6))
					require.NoError(t, err)
				}
			}
			if earlier >= 0 {
				ask(true)
				time.Sleep(earlier)
			}
			ask(false)

			stopped := stopWithin(dp, 10*time.Second)
			time.Sleep(5 * idleAtStop)
			_, _ = up.Write([]byte("answer"))
			_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, err := client.Read(make([]byte, 6))
			assert.NoError(t, err, "the answer came after the reset")
			_ = client.Close()
			_ = up.Close()
			<-stopped
		})
	}
}

// Removing a service waits for its idle connections as before: they may
// still be used.
func TestDrain_KeepsIdleConnections(t *testing.T) {
	shortIdleAtStop(t, 100*time.Millisecond)
	dp, svc := startDraining(t, startEcho(t).Port, 5*time.Second)
	conn := dialPort(t, svc.Ports[0].Port)
	ping(t, conn)
	dp.UnregisterService(svc.ID)
	time.Sleep(5 * idleAtStop)
	ping(t, conn)
}

// A connection the dataplane made for the ingress is seen from the instance's
// side only. Once the ingress has passed on an answer and waits for more, with
// nothing moving, it is cut at stop. A request still waiting for its answer,
// or an answer the ingress still holds for a client that stopped reading,
// keeps the whole drain.
func TestStop_IngressConnections(t *testing.T) {
	for name, tc := range map[string]struct {
		answered, again, passedOn, cut bool
	}{
		"answer passed on, then idle": {answered: true, passedOn: true, cut: true},
		"waiting for an answer":       {},
		"asked again after an answer": {answered: true, again: true, passedOn: true},
		"answer not passed on":        {answered: true},
	} {
		t.Run(name, func(t *testing.T) {
			shortIdleAtStop(t, 300*time.Millisecond)
			target, upstreams := startUpstream(t)
			dp, svc := startDraining(t, target, 10*time.Second)
			dp.markFresh()
			conn, instance := dialThroughIngress(t, dp, svc.Ports[0].Port, upstreams)
			roundTripOn(t, conn, instance)
			_ = conn.SetDeadline(time.Time{})
			_ = instance.SetDeadline(time.Time{})
			if tc.answered {
				_, _ = instance.Write([]byte("answer"))
				_, err := io.ReadFull(conn, make([]byte, 6))
				require.NoError(t, err)
			}
			if tc.again {
				_, _ = conn.Write([]byte("x"))
				_, err := instance.Read(make([]byte, 1))
				require.NoError(t, err)
			}
			// The ingress always has a read waiting once it has passed
			// everything on.
			next := make(chan error, 1)
			readNext := func() {
				go func() {
					_, err := io.ReadFull(conn, make([]byte, 6))
					next <- err
				}()
			}
			if tc.passedOn {
				readNext()
			}

			start := time.Now()
			stopped := stopWithin(dp, 10*time.Second)
			if tc.cut {
				wantReset(t, "instance", instance)
				<-stopped
				assert.Less(t, time.Since(start), 5*idleAtStop)
				return
			}
			time.Sleep(5 * idleAtStop)
			select {
			case <-stopped:
				t.Fatal("stopped while the ingress was not done")
			default:
			}
			_, _ = instance.Write([]byte("answer"))
			if !tc.passedOn {
				readNext()
			}
			select {
			case err := <-next:
				assert.NoError(t, err, "the connection was cut")
			case <-time.After(2 * time.Second):
				t.Fatal("no answer")
			}
			_ = conn.Close()
			_ = instance.Close()
			<-stopped
		})
	}
}

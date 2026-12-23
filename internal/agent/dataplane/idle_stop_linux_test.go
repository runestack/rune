//go:build linux

package dataplane

import (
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

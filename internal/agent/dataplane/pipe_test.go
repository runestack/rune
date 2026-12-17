package dataplane

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// proxied returns both ends of a connection through a service.
func proxied(t *testing.T) (client, upstream *net.TCPConn) {
	t.Helper()
	target, upstreams := startUpstream(t)
	_, svc := startDraining(t, target, 10*time.Second)
	client = dialPort(t, svc.Ports[0].Port).(*net.TCPConn)
	upstream = (<-upstreams).(*net.TCPConn)
	t.Cleanup(func() { _ = client.Close(); _ = upstream.Close() })
	return client, upstream
}

func eachWay(t *testing.T, f func(t *testing.T, from, to *net.TCPConn)) {
	t.Run("download", func(t *testing.T) { client, upstream := proxied(t); f(t, upstream, client) })
	t.Run("upload", func(t *testing.T) { client, upstream := proxied(t); f(t, client, upstream) })
}

// A transfer that breaks off must not look finished to whoever receives it.
func TestPipe_PassesAResetOn(t *testing.T) {
	eachWay(t, func(t *testing.T, from, to *net.TCPConn) {
		_, _ = from.Write([]byte("half"))
		_, _ = io.ReadFull(to, make([]byte, 4))
		reset(from)
		wantReset(t, "receiver", to)
	})
}

// With a send to it under way, the broken end can fail that send first. Reading
// from it then reports a normal end.
func TestPipe_PassesAResetOnWhileSending(t *testing.T) {
	eachWay(t, func(t *testing.T, from, to *net.TCPConn) {
		_, _ = from.Write([]byte("half"))
		_, _ = io.ReadFull(to, make([]byte, 4))
		_ = to.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		for buf, err := make([]byte, 64<<10), error(nil); err == nil; {
			_, err = to.Write(buf) // until nothing takes any more
		}
		reset(from)
		wantReset(t, "receiver", to)
	})
}

// A server that refuses the rest of an upload answers, then closes without
// reading it, which is a reset. The answer has to arrive, however slowly it
// is read.
func TestPipe_DeliversWhatCameBeforeAReset(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("other kernels drop received data when a reset arrives")
	}
	eachWay(t, func(t *testing.T, from, to *net.TCPConn) {
		_ = to.SetReadBuffer(32 << 10)
		_, _ = to.Write([]byte("never read"))
		sent := bytes.Repeat([]byte("x"), 256<<10)
		if _, err := from.Write(sent); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the proxy has all of it", func() bool { return undelivered(from) == 0 })
		_ = from.Close()
		var got bytes.Buffer
		buf := make([]byte, 64<<10)
		for {
			time.Sleep(5 * time.Millisecond)
			_ = to.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, err := to.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				if !errors.Is(err, syscall.ECONNRESET) {
					t.Errorf("got %v, want a reset", err)
				}
				break
			}
		}
		if got.Len() != len(sent) {
			t.Errorf("got %d of %d bytes", got.Len(), len(sent))
		}
	})
}

// Some protocols end one direction and keep using the other.
func TestPipe_KeepsAHalfClosedConnectionOpen(t *testing.T) {
	eachWay(t, func(t *testing.T, from, to *net.TCPConn) {
		_, _ = from.Write([]byte("question"))
		_ = from.CloseWrite()
		_ = to.SetReadDeadline(time.Now().Add(2 * time.Second))
		if got, err := io.ReadAll(to); err != nil || string(got) != "question" {
			t.Fatalf("got %q, %v", got, err)
		}
		time.Sleep(100 * time.Millisecond)
		_, _ = to.Write([]byte("answer"))
		_ = to.Close()
		_ = from.SetReadDeadline(time.Now().Add(2 * time.Second))
		if got, err := io.ReadAll(from); err != nil || string(got) != "answer" {
			t.Errorf("got %q, %v", got, err)
		}
	})
}

// The answer to a half-closed question can still break off.
func TestPipe_PassesAResetOnAfterAHalfClose(t *testing.T) {
	eachWay(t, func(t *testing.T, from, to *net.TCPConn) {
		_ = to.CloseWrite()
		_, _ = io.Copy(io.Discard, from)
		_, _ = from.Write([]byte("half"))
		_, _ = io.ReadFull(to, make([]byte, 4))
		reset(from)
		wantReset(t, "receiver", to)
	})
}

func TestPipe_BothSidesMayCloseAtOnce(t *testing.T) {
	target, upstreams := startUpstream(t)
	_, svc := startDraining(t, target, 10*time.Second)
	for i := 0; i < 50; i++ {
		client := dialPort(t, svc.Ports[0].Port)
		upstream := <-upstreams
		ends := make(chan error, 2)
		for _, c := range []net.Conn{client, upstream} {
			go func() {
				_, _ = c.Write([]byte("bye"))
				_ = c.(*net.TCPConn).CloseWrite()
				got, err := io.ReadAll(c)
				if err == nil && string(got) != "bye" {
					err = fmt.Errorf("got %q", got)
				}
				ends <- err
			}()
		}
		for range 2 {
			if err := <-ends; err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		}
		_, _ = client.Close(), upstream.Close()
	}
}

func TestAwaitDelivery_GivesUpOnAReceiverThatTakesNothing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux waits")
	}
	defer func(d time.Duration) { maxStall = d }(maxStall)
	maxStall = 300 * time.Millisecond
	port, accepted := startUpstream(t)
	c := dialPort(t, port)
	defer (<-accepted).Close()
	_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	for buf, err := make([]byte, 64<<10), error(nil); err == nil; {
		_, err = c.Write(buf)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	awaitDelivery(ctx, &side{Conn: c})
	if took := time.Since(start); took < maxStall || ctx.Err() != nil {
		t.Errorf("gave up after %s", took)
	}

	maxStall = time.Minute
	ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	awaitDelivery(ctx, &side{Conn: c})
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a cut took %s", took)
	}
}

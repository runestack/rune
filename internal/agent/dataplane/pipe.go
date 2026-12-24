package dataplane

import (
	"context"
	"net"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// maxStall is how long data may wait for a receiver that takes none of it. A
// slow one acknowledges nothing until a good part of its buffer is free, which
// takes minutes at 1 kB/s.
var maxStall = 10 * time.Minute

// maxPoll is the longest time between two looks at what is still waiting.
const maxPoll = time.Second

// pipe copies both ways until both sides have ended. Each side sees the other
// end the way it did: a normal close, possibly of one direction only, or a
// reset. Closing both connections ends it; cut says that this has happened.
// aSpokeLast says whether the last data passed on came from a.
func pipe(cut context.Context, a, b net.Conn, aSpokeLast *atomic.Bool) {
	sideA, sideB := &side{Conn: a}, &side{Conn: b}
	done := make(chan struct{})
	go func() {
		defer close(done)
		forward(cut, sideA, sideB, func() { aSpokeLast.Store(false) })
	}()
	forward(cut, sideB, sideA, func() { aSpokeLast.Store(true) })
	<-done
}

// side is one of the two connections of a pipe.
type side struct {
	net.Conn
	ended atomic.Bool // everything for it was sent, and its write side closed
}

// forward copies from one side to the other, then passes on how it ended.
func forward(cut context.Context, to, from *side, spoke func()) {
	_, err := copyNoting(to.Conn, from.Conn, spoke)
	switch {
	case err == nil && !from.broken():
		to.ended.Store(true)
		_ = closeWrite(to.Conn)
	case to.broken():
		// What it sent before it broke may still be on its way to from.
		// The copy in that direction passes the reset on.
	default:
		// A reset discards what isn't delivered yet, such as the answer of a
		// server that refused the rest of an upload.
		awaitDelivery(cut, to)
		reset(to.Conn)
	}
}

// broken reports whether the connection is gone without a normal close. Reading
// doesn't always tell: if writing to it failed first, reading ends normally.
func (s *side) broken() bool {
	gone := false
	control(s.Conn, func(fd int) {
		_, err := unix.Getpeername(fd)
		gone = err != nil
	})
	// After closing normally both ways it has no peer either. ended is set
	// before the close, so it has to be read after asking for the peer.
	return gone && !s.ended.Load()
}

// awaitDelivery returns once to has acknowledged everything sent to it, or
// has stopped taking any of it.
func awaitDelivery(cut context.Context, to *side) {
	// Most wait for a moment. Many that have stopped reading can wait at once.
	interval := 5 * time.Millisecond
	tick := time.NewTimer(interval)
	defer tick.Stop()
	left, progress := undelivered(to.Conn), time.Now()
	for left > 0 && time.Since(progress) < maxStall && !to.broken() {
		select {
		case <-cut.Done():
			return
		case <-tick.C:
			interval = min(interval*3/2, maxPoll)
			tick.Reset(interval)
		}
		if now := undelivered(to.Conn); now != left {
			left, progress = now, time.Now()
		}
	}
}

func control(c net.Conn, f func(fd int)) {
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	if raw, err := tcp.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) { f(int(fd)) })
	}
}

// closeWrite half-closes a TCP conn's write side; for non-TCP conns
// it falls back to a full close.
func closeWrite(c net.Conn) error {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := c.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

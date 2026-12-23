package dataplane

import (
	"io"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// undelivered returns how many sent bytes the peer hasn't acknowledged.
func undelivered(c net.Conn) int {
	n := 0
	control(c, func(fd int) { n, _ = unix.IoctlGetInt(fd, unix.SIOCOUTQ) })
	return n
}

// idleFor returns how long c has neither sent nor received data, or 0 while
// data sent to it waits for its peer, such as a reader that stopped reading.
func idleFor(c net.Conn) time.Duration {
	if undelivered(c) > 0 {
		return 0
	}
	var idle time.Duration
	control(c, func(fd int) {
		if info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
			idle = time.Duration(min(info.Last_data_sent, info.Last_data_recv)) * time.Millisecond
		}
	})
	return idle
}

// copyNoting copies like io.Copy and calls spoke before passing data on. It
// waits for data without reading it, so the copy still goes from socket to
// socket in the kernel and needs no buffer while the connection is idle. The
// kernel's own times can't tell which side spoke last when both spoke within
// one clock tick.
func copyNoting(to, from net.Conn, spoke func()) (int64, error) {
	tcp, ok := from.(*net.TCPConn)
	if !ok {
		return io.Copy(to, from)
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return io.Copy(to, from)
	}
	var total int64
	peek := make([]byte, 1)
	for {
		queued := 0
		var failed error
		if err := raw.Read(func(fd uintptr) bool {
			n, _, err := unix.Recvfrom(int(fd), peek, unix.MSG_PEEK|unix.MSG_DONTWAIT)
			switch {
			case err == unix.EAGAIN || err == unix.EINTR:
				return false // wait until readable
			case err != nil:
				failed = err // reported once: a read after this would see a normal end
			case n > 0:
				queued, _ = unix.IoctlGetInt(int(fd), unix.SIOCINQ)
				queued = max(queued, 1)
			}
			return true
		}); err != nil {
			return total, err
		}
		if failed != nil {
			return total, failed
		}
		if queued == 0 {
			return total, nil // the end
		}
		spoke()
		n, err := io.CopyN(to, from, int64(queued))
		total += n
		if err != nil {
			return total, err
		}
	}
}

// unread returns how many received bytes on c haven't been read yet.
func unread(c net.Conn) int {
	n := 0
	control(c, func(fd int) { n, _ = unix.IoctlGetInt(fd, unix.SIOCINQ) })
	return n
}

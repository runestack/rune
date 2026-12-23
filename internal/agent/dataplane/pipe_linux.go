package dataplane

import (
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

package dataplane

import (
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// setStallLimit makes the kernel end a connection when its peer accepts none
// of the data waiting for it for that long. Zero means no limit.
func setStallLimit(c net.Conn, limit time.Duration) {
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	if raw, err := tcp.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) {
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(limit.Milliseconds()))
		})
	}
}

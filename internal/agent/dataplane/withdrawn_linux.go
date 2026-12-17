package dataplane

import (
	"net"

	"golang.org/x/sys/unix"
)

// sendProgress returns how many bytes the peer has acknowledged, and whether
// more are waiting for it to make room. If it has vanished, the kernel gives up
// by itself.
func sendProgress(c net.Conn) (acked uint64, waiting bool) {
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		return 0, false
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return 0, false
	}
	_ = raw.Control(func(fd uintptr) {
		if info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
			acked, waiting = info.Bytes_acked, info.Notsent_bytes > 0
		}
	})
	return acked, waiting
}

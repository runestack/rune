package dataplane

import (
	"net"

	"golang.org/x/sys/unix"
)

// undelivered returns how many sent bytes the peer hasn't acknowledged.
func undelivered(c net.Conn) int {
	n := 0
	control(c, func(fd int) { n, _ = unix.IoctlGetInt(fd, unix.SIOCOUTQ) })
	return n
}

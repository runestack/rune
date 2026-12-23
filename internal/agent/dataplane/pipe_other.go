//go:build !linux

package dataplane

import "net"

// Other kernels drop what a program hasn't read yet when a reset arrives, so
// waiting for the delivery wouldn't save it.
func undelivered(net.Conn) int { return 0 }

//go:build !linux

package dataplane

import (
	"net"
	"time"
)

// Other kernels drop what a program hasn't read yet when a reset arrives, so
// waiting for the delivery wouldn't save it.
func undelivered(net.Conn) int { return 0 }

// idleFor reports no connection idle here, so the stop waits for all of them.
func idleFor(net.Conn) time.Duration { return 0 }

func spokeLast(net.Conn) bool { return false }

//go:build !linux

package dataplane

import (
	"io"
	"net"
	"time"
)

// Other kernels drop what a program hasn't read yet when a reset arrives, so
// waiting for the delivery wouldn't save it.
func undelivered(net.Conn) int { return 0 }

// idleFor reports no connection idle here, so the stop waits for all of them.
func idleFor(net.Conn) time.Duration { return 0 }

// copyNoting copies without noting who spoke: idleFor never lets the stop cut
// a connection here.
func copyNoting(to, from net.Conn, _ func()) (int64, error) { return io.Copy(to, from) }

func unread(net.Conn) int { return 0 }

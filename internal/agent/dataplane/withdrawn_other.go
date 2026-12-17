//go:build !linux

package dataplane

import (
	"net"
	"time"
)

// Only Linux can limit a connection that stands still.
func setStallLimit(net.Conn, time.Duration) {}

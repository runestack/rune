//go:build !linux

package dataplane

import "net"

// sendProgress only works on Linux. Elsewhere nothing seems to be waiting, so no
// connection is ended.
func sendProgress(net.Conn) (acked uint64, waiting bool) { return 0, false }

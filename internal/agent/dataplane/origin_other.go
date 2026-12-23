//go:build !linux

package dataplane

import "net"

// nodeNetworks tells callers on this node from those outside it. Elsewhere
// than on Linux services listen on loopback only, so every caller is local.
type nodeNetworks struct{}

func newNodeNetworks() *nodeNetworks { return &nodeNetworks{} }

func (*nodeNetworks) outside(net.IP) (bool, error) { return false, nil }

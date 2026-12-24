//go:build !linux

package dataplane

import "net"

// localVIPHost is a no-op off Linux (dev-mode uses 127.0.0.1 listeners).
type localVIPHost struct{}

func newLocalVIPHost(*net.IPNet) *localVIPHost { return &localVIPHost{} }

func (h *localVIPHost) holdRange() error { return nil }
func (h *localVIPHost) add(net.IP) error { return nil }
func (h *localVIPHost) remove(net.IP)    {}

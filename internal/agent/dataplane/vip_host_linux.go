//go:build linux

package dataplane

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"syscall"

	"github.com/vishvananda/netlink"

	"github.com/runestack/rune/pkg/networking/vip"
)

// localVIPHost adds/removes service VIP /32 addresses on loopback so
// production-mode proxy listeners can bind and receive traffic from
// containers via the docker bridge gateway.
type localVIPHost struct {
	serviceRange *net.IPNet

	mu   sync.Mutex
	refs map[string]int // VIP string -> refcount
}

func newLocalVIPHost(serviceRange *net.IPNet) *localVIPHost {
	return &localVIPHost{serviceRange: serviceRange, refs: make(map[string]int)}
}

func (h *localVIPHost) holdRange() error {
	if h.serviceRange == nil {
		return nil
	}
	return vip.HoldRange(h.serviceRange)
}

func (h *localVIPHost) add(ip net.IP) error {
	if ip == nil {
		return nil
	}
	key := ip.String()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refs[key] > 0 {
		h.refs[key]++
		return nil
	}
	if err := addLoopbackVIP(ip); err != nil {
		return err
	}
	h.refs[key] = 1
	return nil
}

func (h *localVIPHost) remove(ip net.IP) {
	if ip == nil {
		return
	}
	key := ip.String()
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.refs[key]
	if n <= 1 {
		delete(h.refs, key)
		// Reloading the node's network settings can have removed the rules.
		_ = h.holdRange()
		_ = removeLoopbackVIP(ip)
		return
	}
	h.refs[key] = n - 1
}

func addLoopbackVIP(ip net.IP) error {
	link, err := netlink.LinkByName("lo")
	if err != nil {
		return fmt.Errorf("loopback link: %w", err)
	}
	addr, err := netlink.ParseAddr(ip.String() + "/32")
	if err != nil {
		return fmt.Errorf("parse VIP addr: %w", err)
	}
	if err := netlink.AddrAdd(link, addr); err != nil {
		if isAddrExists(err) {
			return nil
		}
		return fmt.Errorf("addr add %s: %w", ip, err)
	}
	return nil
}

func removeLoopbackVIP(ip net.IP) error {
	link, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	addr, err := netlink.ParseAddr(ip.String() + "/32")
	if err != nil {
		return err
	}
	if err := netlink.AddrDel(link, addr); err != nil {
		if isAddrNotPresent(err) {
			return nil
		}
		return err
	}
	return nil
}

// isAddrExists reports whether err is the kernel's "address already
// assigned" response to AddrAdd. netlink surfaces the raw errno, so we
// match on it rather than on error text.
func isAddrExists(err error) bool {
	return errors.Is(err, syscall.EEXIST)
}

// isAddrNotPresent reports whether err is the kernel's "no such
// address" response to AddrDel.
func isAddrNotPresent(err error) bool {
	return errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.ENODEV)
}

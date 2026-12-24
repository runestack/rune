package dataplane

import (
	"net"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// minStandstill is how long a connection may stand still, or longer if its
// service takes longer to drain. A receiver that reads slowly acknowledges
// nothing until a good part of its buffer is free, which takes minutes at 1 kB/s.
const minStandstill = 10 * time.Minute

// standstillCheck is how often a connection is checked for progress.
const standstillCheck = 5 * time.Second

// withdrawals ends connections that stand still although the instance serving
// them left its service. Such a connection doesn't end by itself: while the
// proxy waits for a client that has stopped reading, it can't notice that the
// instance is gone.
//
// Connections that make progress, or have nothing to send, go on: the instance
// may still be finishing its work, or come back.
type withdrawals struct {
	cache *Cache
	limit func(serviceID string) time.Duration // takes locks, so call it without mu
	every time.Duration

	mu    sync.Mutex
	conns map[string]map[*openConn]struct{} // by service ID
}

// openConn is a client's connection and the one to the instance serving it,
// or only the latter for the ingress, whose clients the dataplane doesn't see.
type openConn struct {
	conns          []net.Conn
	instanceID, ip string

	// Only while the instance is gone:
	check *time.Timer
	moved time.Time // when it last made progress, or had nothing to send
	acked uint64    // by both sides
}

func newWithdrawals(cache *Cache, limit func(string) time.Duration) *withdrawals {
	return &withdrawals{cache: cache, limit: limit, every: standstillCheck, conns: map[string]map[*openConn]struct{}{}}
}

// track follows a connection until the returned function is called.
func (w *withdrawals) track(serviceID string, ep types.Endpoint, conns ...net.Conn) (done func()) {
	c := &openConn{conns: conns, instanceID: ep.InstanceID, ip: ep.IP}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conns[serviceID] == nil {
		w.conns[serviceID] = map[*openConn]struct{}{}
	}
	w.conns[serviceID][c] = struct{}{}
	eps, _ := w.cache.Get(serviceID)
	w.apply(serviceID, c, eps) // the instance may have left while it was dialled
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		c.unlimit()
		delete(w.conns[serviceID], c)
		if len(w.conns[serviceID]) == 0 {
			delete(w.conns, serviceID)
		}
	}
}

// endpointsChanged has to be called after each change to the cache.
func (w *withdrawals) endpointsChanged(serviceID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.conns[serviceID]) == 0 {
		return
	}
	eps, _ := w.cache.Get(serviceID) // a copy, so once for all of them
	for c := range w.conns[serviceID] {
		w.apply(serviceID, c, eps)
	}
}

func (w *withdrawals) apply(serviceID string, c *openConn, eps []types.Endpoint) {
	withdrawn := true
	for _, ep := range eps {
		if ep.InstanceID == c.instanceID && ep.IP == c.ip {
			withdrawn = false
		}
	}
	switch {
	case !withdrawn:
		c.unlimit()
	case c.check == nil:
		c.moved = time.Now()
		c.check = time.AfterFunc(w.every, func() { w.checkProgress(serviceID, c) })
	}
}

func (w *withdrawals) checkProgress(serviceID string, c *openConn) {
	limit := w.limit(serviceID)
	w.mu.Lock()
	defer w.mu.Unlock()
	if c.check == nil {
		return // closed, or the instance came back
	}
	acked, waiting := c.progress()
	if acked != c.acked || !waiting {
		c.acked, c.moved = acked, time.Now()
	}
	if time.Since(c.moved) >= limit {
		reset(c.conns...)
		return
	}
	c.check.Reset(w.every)
}

// progress returns how much both sides have acknowledged so far, and whether
// there is more to send to either.
func (c *openConn) progress() (acked uint64, waiting bool) {
	for _, conn := range c.conns {
		a, w := sendProgress(conn)
		acked += a
		waiting = waiting || w
	}
	return acked, waiting
}

func (c *openConn) unlimit() {
	if c.check != nil {
		c.check.Stop()
		c.check = nil
	}
}

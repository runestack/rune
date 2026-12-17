package dataplane

import (
	"net"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// withdrawals limits how long a connection to an instance that left its
// service may stand still. Such a connection doesn't end by itself: while the
// proxy waits for a client that has stopped reading, it can't notice that the
// instance is gone.
//
// Connections that make progress, or have nothing to send, aren't limited: the
// instance may still be finishing its work, or come back.
type withdrawals struct {
	cache *Cache
	limit time.Duration

	mu    sync.Mutex
	conns map[string]map[*openConn]struct{} // by service ID
}

// openConn is a client's connection and the one to the instance serving it.
type openConn struct {
	client, upstream net.Conn
	instanceID, ip   string
	limited          bool
}

func newWithdrawals(cache *Cache, limit time.Duration) *withdrawals {
	return &withdrawals{cache: cache, limit: limit, conns: map[string]map[*openConn]struct{}{}}
}

// track follows a connection until the returned function is called.
func (w *withdrawals) track(serviceID string, client, upstream net.Conn, ep types.Endpoint) (done func()) {
	c := &openConn{client: client, upstream: upstream, instanceID: ep.InstanceID, ip: ep.IP}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.conns[serviceID] == nil {
		w.conns[serviceID] = map[*openConn]struct{}{}
	}
	w.conns[serviceID][c] = struct{}{}
	w.apply(serviceID, c) // the instance may have left while it was dialled
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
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
	for c := range w.conns[serviceID] {
		w.apply(serviceID, c)
	}
}

func (w *withdrawals) apply(serviceID string, c *openConn) {
	withdrawn := true
	eps, _ := w.cache.Get(serviceID)
	for _, ep := range eps {
		if ep.InstanceID == c.instanceID && ep.IP == c.ip {
			withdrawn = false
		}
	}
	if withdrawn == c.limited {
		return
	}
	c.limited = withdrawn
	limit := time.Duration(0)
	if withdrawn {
		limit = w.limit
	}
	setStallLimit(c.client, limit)
	setStallLimit(c.upstream, limit)
}

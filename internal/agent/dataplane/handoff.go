package dataplane

import (
	"fmt"
	"net"
	"sync"
)

// handoffs holds the TCP listeners for VIP ports that the ingress already
// listens on. The ingress binds them on every address, so nothing can bind
// <vip>:80 as well; it receives the VIP's connections and hands them over.
type handoffs struct {
	mu        sync.RWMutex
	listeners map[string]*handoffListener // by "ip:port"
}

func (h *handoffs) listen(ip net.IP, port int) (net.Listener, error) {
	addr := &net.TCPAddr{IP: ip, Port: port}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listeners[addr.String()] != nil {
		return nil, fmt.Errorf("%s already has a listener", addr)
	}
	if h.listeners == nil {
		h.listeners = make(map[string]*handoffListener)
	}
	l := &handoffListener{from: h, addr: addr, conns: make(chan net.Conn), closed: make(chan struct{})}
	h.listeners[addr.String()] = l
	return l, nil
}

// deliver gives conn to the listener on the address it was made to, and
// reports whether there is one.
func (h *handoffs) deliver(conn net.Conn) bool {
	h.mu.RLock()
	l := h.listeners[conn.LocalAddr().String()]
	h.mu.RUnlock()
	if l == nil {
		return false
	}
	select {
	case l.conns <- conn:
		return true
	case <-l.closed:
		return false
	}
}

// handoffListener is a net.Listener without a socket: its connections come
// from handoffs.deliver.
type handoffListener struct {
	from   *handoffs
	addr   *net.TCPAddr
	conns  chan net.Conn
	once   sync.Once
	closed chan struct{}
}

func (l *handoffListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *handoffListener) Addr() net.Addr { return l.addr }

func (l *handoffListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		l.from.mu.Lock()
		delete(l.from.listeners, l.addr.String())
		l.from.mu.Unlock()
	})
	return nil
}

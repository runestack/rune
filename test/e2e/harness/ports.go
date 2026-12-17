//go:build e2e
// +build e2e

package harness

import (
	"fmt"
	"net"
	"strings"
	"testing"
)

// freeAddrs asks the OS for n free ports and returns them as
// "127.0.0.1:<port>". All n stay bound until the last is picked: the OS may
// hand out a released port again at once, so picking them one by one can
// return the same port twice.
func freeAddrs(t *testing.T, n int) []string {
	t.Helper()
	addrs := make([]string, 0, n)
	for range n {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("harness: allocate port: %v", err)
		}
		defer l.Close()
		addrs = append(addrs, fmt.Sprintf("127.0.0.1:%d", l.Addr().(*net.TCPAddr).Port))
	}
	return addrs
}

// serverAddrs is where one runed listens.
type serverAddrs struct {
	grpc, http, ingressHTTP, ingressHTTPS string
}

func pickServerAddrs(t *testing.T) serverAddrs {
	t.Helper()
	a := freeAddrs(t, 4)
	return serverAddrs{grpc: a[0], http: a[1], ingressHTTP: a[2], ingressHTTPS: a[3]}
}

// takenIn reports whether a runed log says one of these addresses was
// already in use.
func (a serverAddrs) takenIn(log string) bool {
	for _, addr := range []string{a.grpc, a.http, a.ingressHTTP, a.ingressHTTPS} {
		if strings.Contains(log, addr+": bind: address already in use") {
			return true
		}
	}
	return false
}

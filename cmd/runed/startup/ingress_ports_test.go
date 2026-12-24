package startup

import (
	"net"
	"slices"
	"testing"
)

func TestIngressWildcardPorts(t *testing.T) {
	for _, tc := range []struct {
		http, https string
		dev         bool
		want        []int
	}{
		{"", "", false, []int{80, 443}},
		{"", "", true, []int{8080, 8443}},
		{":8000", "0.0.0.0:8444", false, []int{8000, 8444}},
		{"[::]:80", "", false, []int{80, 443}},
		{"203.0.113.7:80", ":443", false, []int{443}},
		{"203.0.113.7:80", "[2001:db8::1]:443", false, nil},
		{"localhost:80", "", false, []int{443}},
	} {
		if got := ingressWildcardPorts(tc.http, tc.https, tc.dev); !slices.Equal(got, tc.want) {
			t.Errorf("%q, %q, dev=%v: got %v, want %v", tc.http, tc.https, tc.dev, got, tc.want)
		}
	}
}

type connTo struct {
	net.Conn
	local net.Addr
}

func (c connTo) LocalAddr() net.Addr { return c.local }

// The ingress gives the dataplane every connection it accepts, so the
// dataplane has to know which addresses are services'.
func TestDataplaneKnowsTheServiceRange(t *testing.T) {
	b, cp := testBoot(t, "edge", "")
	n := mustBuildNode(b, cp)
	for ip, want := range map[string]bool{"10.96.200.200": true, "203.0.113.7": false} {
		conn, _ := net.Pipe()
		defer conn.Close()
		if got := n.dataplane.TakeConn(connTo{conn, &net.TCPAddr{IP: net.ParseIP(ip), Port: 80}}); got != want {
			t.Errorf("connection to %s taken: %v, want %v", ip, got, want)
		}
	}
}

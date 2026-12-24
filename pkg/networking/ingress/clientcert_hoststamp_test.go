package ingress

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
)

// Router.Apply derives HostRequiresClientCert over the normalized host, so a
// plain sibling is protected no matter how the clientCert service spelled its
// host — a port suffix, a leading dot, or different case must not leave a gap.
func TestRouterApply_StampsProtectedHostAcrossSpellings(t *testing.T) {
	for _, ccHost := range []string{"h.example.com", "h.example.com:443", ".h.example.com", "H.Example.com"} {
		r := NewRouter()
		r.Apply([]Route{
			{Host: "h.example.com", Namespace: "web", Service: "pub", Port: 8080, Path: "/pub"},
			{Host: ccHost, Namespace: "prod", Service: "api", Port: 8080, Path: "/secure", RequireClientCert: true},
			{Host: "other.example.com", Namespace: "web", Service: "ext", Port: 8080, Path: "/"},
		})

		plain, ok := r.Match("h.example.com", "/pub")
		if !ok {
			t.Fatalf("[%s] no plain route", ccHost)
		}
		if plain.RequireClientCert {
			t.Errorf("[%s] plain sibling must not declare clientCert itself", ccHost)
		}
		if !plain.HostRequiresClientCert {
			t.Errorf("[%s] plain sibling not stamped HostRequiresClientCert", ccHost)
		}
		cc, _ := r.Match("h.example.com", "/secure")
		if !cc.RequireClientCert || !cc.HostRequiresClientCert {
			t.Errorf("[%s] clientCert route flags = %v/%v, want both true", ccHost, cc.RequireClientCert, cc.HostRequiresClientCert)
		}
		if other, _ := r.Match("other.example.com", "/"); other.HostRequiresClientCert {
			t.Errorf("[%s] unrelated host wrongly stamped", ccHost)
		}
	}
}

// Over a real TLS connection, a plain route that shares a host with a clientCert
// route fails closed (503) while the CA is unloaded — for every spelling of the
// clientCert host. Before the stamp moved into Router.Apply the plain route
// answered 200 when the clientCert service spelled its host with a port or a
// leading dot, because the controller's lowercase-only key missed the route.
func TestClientCert_PlainSiblingFailsClosedWhenCAMissing(t *testing.T) {
	const host = "stamp.example.com"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "B")
	}))
	t.Cleanup(backend.Close)
	bhost, bport, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	bpn, _ := strconv.Atoi(bport)

	certStore := acme.NewMemCertStore()
	crt, key := generateSelfSignedCert(t, host)
	if err := certStore.Set(context.Background(), host, crt, key); err != nil {
		t.Fatal(err)
	}

	r := NewRouter()
	reg := NewClientCARegistry() // no SetService: the CA is never loaded
	sub, err := New(Config{
		TakeConn:   takeNone,
		Router:     r,
		Challenges: NewMemChallengeStore(),
		Certs:      NewCertLoader(certStore),
		ClientCAs:  reg,
		HTTPAddr:   "127.0.0.1:0",
		HTTPSAddr:  "127.0.0.1:0",
		UpstreamResolver: FuncResolver(func(string, string, int) (string, bool) {
			return net.JoinHostPort(bhost, strconv.Itoa(bpn)), true
		}),
		Logger: log.GetDefaultLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sub.Stop(context.Background()) })
	<-sub.Ready()

	get := func(path string) int {
		conn, err := tls.Dial("tcp", sub.HTTPSAddr(), &tls.Config{ServerName: host, InsecureSkipVerify: true})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, host)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		return resp.StatusCode
	}

	for _, ccHost := range []string{host + ":443", "." + host, "STAMP.example.com"} {
		// Only RequireClientCert is set; Apply derives the plain sibling's stamp.
		r.Apply([]Route{
			{Host: host, Namespace: "web", Service: "pub", Port: bpn, Path: "/pub"},
			{Host: ccHost, Namespace: "prod", Service: "api", Port: bpn, Path: "/secure", RequireClientCert: true},
		})
		if code := get("/pub"); code != http.StatusServiceUnavailable {
			t.Errorf("clientCert host %q: plain /pub = %d, want 503 (fail closed)", ccHost, code)
		}
		if code := get("/secure"); code != http.StatusServiceUnavailable {
			t.Errorf("clientCert host %q: /secure = %d, want 503 (fail closed)", ccHost, code)
		}
	}
}

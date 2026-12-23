package ingress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strconv"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
	"golang.org/x/net/http2"
)

// The signature-check budget is shared across the HTTP/2 streams of one
// connection (ConnContext attaches it, and the gate passes cv.budget into every
// verify). So two requests to different pools on one connection draw from the
// same allowance: the first drains most of it and the second, needing more than
// what remains, starves and is refused — even though it would be accepted on a
// fresh connection. If ConnContext is dropped or the gate passes a nil budget,
// each request gets its own fresh allowance and the second wrongly succeeds.
func TestClientCert_BudgetSharedAcrossStreamsOnAConnection(t *testing.T) {
	corp := newTestCA(t, "corp")
	intCert, intKey := signCert(t, caTmpl("int", 0), corp.cert, corp.key)
	leaf, leafKey := signCert(t, clientLeafTmpl("leaf"), intCert, intKey)
	clientCert := tls.Certificate{Certificate: [][]byte{leaf.Raw, intCert.Raw}, PrivateKey: leafKey, Leaf: leaf}

	// Each pool: D decoys that share the intermediate's issuer name ("corp") but
	// not its key, then the genuine corp CA. Verifying the presented "int" spends
	// D+1 checks (D failed decoys, then corp). With D=20 one verify spends 21 of
	// 32; a second verify on the shared budget has only 11 left and never reaches
	// corp. On a fresh budget 21<=32 succeeds. Two separate pools so the
	// per-connection verify cache does not short-circuit the second request.
	const D = 20
	poolWithDecoys := func() []*x509.Certificate {
		dk := p256k()
		out := make([]*x509.Certificate, 0, D+1)
		for i := 0; i < D; i++ {
			c := caTmpl("corp", i)
			out = append(out, mkCert(t, c, c, dk.Public(), dk))
		}
		return append(out, corp.cert)
	}

	certStore := acme.NewMemCertStore()
	crt, key := generateSelfSignedCert(t, mtlsHost)
	if err := certStore.Set(context.Background(), mtlsHost, crt, key); err != nil {
		t.Fatal(err)
	}

	r := NewRouter()
	r.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "a", Port: 1, Path: "/a", RequireClientCert: true},
		{Host: mtlsHost, Namespace: "prod", Service: "b", Port: 1, Path: "/b", RequireClientCert: true},
	})
	reg := NewClientCARegistry()
	reg.SetService("prod", "a", mtlsHost, poolWithDecoys())
	reg.SetService("prod", "b", mtlsHost, poolWithDecoys())

	backend := newOKBackend(t)
	sub, err := New(Config{
		TakeConn: takeNone,
		Router:   r, Challenges: NewMemChallengeStore(), Certs: NewCertLoader(certStore), ClientCAs: reg,
		HTTPAddr: "127.0.0.1:0", HTTPSAddr: "127.0.0.1:0",
		UpstreamResolver: FuncResolver(func(string, string, int) (string, bool) { return backend, true }),
		Logger:           log.GetDefaultLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sub.Stop(context.Background()) })
	<-sub.Ready()

	status := func(cc *http2.ClientConn, path string) int {
		req, _ := http.NewRequest("GET", "https://"+mtlsHost+path, nil)
		resp, err := cc.RoundTrip(req)
		if err != nil {
			t.Fatalf("roundtrip %s: %v", path, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	newConn := func() *http2.ClientConn {
		conn, err := tls.Dial("tcp", sub.HTTPSAddr(), &tls.Config{
			ServerName: mtlsHost, InsecureSkipVerify: true, NextProtos: []string{"h2"},
			Certificates: []tls.Certificate{clientCert},
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		cc, err := (&http2.Transport{}).NewClientConn(conn)
		if err != nil {
			t.Fatalf("h2 conn: %v", err)
		}
		return cc
	}

	// One connection: /a drains the budget, /b then starves.
	cc := newConn()
	if code := status(cc, "/a"); code != http.StatusOK {
		t.Fatalf("/a on a fresh budget = %d, want 200", code)
	}
	if code := status(cc, "/b"); code != http.StatusForbidden {
		t.Fatalf("/b after /a on the same connection = %d, want 403 (shared budget starved)", code)
	}

	// A fresh connection resets the budget, so /b alone succeeds — proving the
	// refusal above was the shared budget, not an unverifiable pool.
	if code := status(newConn(), "/b"); code != http.StatusOK {
		t.Fatalf("/b on its own fresh connection = %d, want 200", code)
	}
}

// newOKBackend starts a backend that 200s everything and returns its host:port.
func newOKBackend(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
}

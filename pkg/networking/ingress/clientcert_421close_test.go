package ingress

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
)

// A 421 (the connection's SNI selects a different host's pool) asks the client
// to reconnect — via Connection: close — only when the per-connection
// signature-check budget is spent; a 421 whose budget is intact leaves the
// connection usable for its own SNI host. This guards the `&& budgetSpent`
// condition: drop it and every 421 would needlessly tear the connection down.
func TestClientCert_421ClosesConnectionOnlyWhenBudgetSpent(t *testing.T) {
	const hostA = mtlsHost
	const hostB = "other.example.com"

	corp := newTestCA(t, "corp")
	intCert, intKey := signCert(t, caTmpl("int", 0), corp.cert, corp.key)
	leaf, leafKey := signCert(t, clientLeafTmpl("leaf"), intCert, intKey)
	clientCert := tls.Certificate{Certificate: [][]byte{leaf.Raw, intCert.Raw}, PrivateKey: leafKey, Leaf: leaf}

	// /spend: 40 "corp"-named decoys drain the whole budget before the genuine
	// corp CA is reached, so verify fails with the budget spent.
	dk := p256k()
	decoys := make([]*x509.Certificate, 0, 41)
	for i := 0; i < 40; i++ {
		c := caTmpl("corp", i)
		decoys = append(decoys, mkCert(t, c, c, dk.Public(), dk))
	}
	spendPool := append(append([]*x509.Certificate{}, decoys...), corp.cert)
	// /cheap: an unrelated CA whose name never matches the intermediate's issuer,
	// so verify fails without spending a single check.
	cheapPool := []*x509.Certificate{newTestCA(t, "unrelated").cert}

	certStore := acme.NewMemCertStore()
	for _, h := range []string{hostA, hostB} {
		crt, key := generateSelfSignedCert(t, h)
		if err := certStore.Set(context.Background(), h, crt, key); err != nil {
			t.Fatal(err)
		}
	}

	r := NewRouter()
	r.Apply([]Route{
		{Host: hostA, Namespace: "prod", Service: "spend", Port: 1, Path: "/spend", RequireClientCert: true},
		{Host: hostA, Namespace: "prod", Service: "cheap", Port: 1, Path: "/cheap", RequireClientCert: true},
		// hostB only exists so the SNI=hostB handshake requests a client cert
		// (ConfigFor keys off the SNI host's CA union); requests still go to hostA.
		{Host: hostB, Namespace: "prod", Service: "bgate", Port: 1, Path: "/", RequireClientCert: true},
	})
	reg := NewClientCARegistry()
	reg.SetService("prod", "spend", hostA, spendPool)
	reg.SetService("prod", "cheap", hostA, cheapPool)
	reg.SetService("prod", "bgate", hostB, []*x509.Certificate{corp.cert})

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

	// A fresh HTTP/1.1 connection with SNI=hostB, then one request for hostA — so
	// the SNI never matches the request Host and the gate returns 421.
	do := func(path string) (int, bool) {
		conn, err := tls.Dial("tcp", sub.HTTPSAddr(), &tls.Config{
			ServerName: hostB, InsecureSkipVerify: true, NextProtos: []string{"http/1.1"},
			Certificates: []tls.Certificate{clientCert},
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, hostA)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("read response for %s: %v", path, err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Close
	}

	if code, closed := do("/cheap"); code != http.StatusMisdirectedRequest || closed {
		t.Fatalf("ordinary 421 (/cheap): status=%d close=%v, want 421 and no close", code, closed)
	}
	if code, closed := do("/spend"); code != http.StatusMisdirectedRequest || !closed {
		t.Fatalf("budget-spent 421 (/spend): status=%d close=%v, want 421 and Connection: close", code, closed)
	}
}

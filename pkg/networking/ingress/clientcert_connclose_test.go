package ingress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
	"golang.org/x/net/http2"
)

// A refusal whose per-connection signature-check budget is spent asks the client
// to reconnect with a "Connection: close" header, not by closing the net.Conn.
// Over HTTP/2 that means a graceful GOAWAY: the 403 is delivered intact, and a
// stream already in flight on the same connection still finishes with its full
// body. Closing the net.Conn directly truncated this response to an EOF and cut
// the sibling stream.
func TestClientCert_BudgetSpent403DoesNotCutSiblingStream(t *testing.T) {
	// A chain the gate must verify through a presented intermediate: leaf -> int
	// -> corp. The budget is spent matching the presented "int" against the
	// trusted CAs that share its issuer name.
	corp := newTestCA(t, "corp")
	intCert, intKey := signCert(t, caTmpl("int", 0), corp.cert, corp.key)
	leaf, leafKey := signCert(t, clientLeafTmpl("leaf"), intCert, intKey)
	clientCert := tls.Certificate{Certificate: [][]byte{leaf.Raw, intCert.Raw}, PrivateKey: leafKey, Leaf: leaf}

	// Decoys that share the intermediate's issuer name ("corp") but not its key.
	// More of them than the budget allows, so verifying "int" against this set
	// runs the budget to zero before it reaches the genuine corp CA behind them.
	dk := p256k()
	decoys := make([]*x509.Certificate, 0, 40)
	for i := 0; i < 40; i++ {
		c := caTmpl("corp", i)
		decoys = append(decoys, mkCert(t, c, c, dk.Public(), dk))
	}

	// Backend: /ok streams, flushes headers, then blocks until the test releases
	// it — so it is provably still in flight when the sibling 403 arrives.
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "start")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "-end")
	}))
	t.Cleanup(backend.Close)
	bhost, bport, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	bpn, _ := strconv.Atoi(bport)

	certStore := acme.NewMemCertStore()
	crt, key := generateSelfSignedCert(t, mtlsHost)
	if err := certStore.Set(context.Background(), mtlsHost, crt, key); err != nil {
		t.Fatal(err)
	}

	r := NewRouter()
	r.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "ok", Port: bpn, Path: "/ok", RequireClientCert: true, HostRequiresClientCert: true},
		{Host: mtlsHost, Namespace: "evil", Service: "spend", Port: bpn, Path: "/spend", RequireClientCert: true, HostRequiresClientCert: true},
	})
	reg := NewClientCARegistry()
	// /ok trusts corp directly — one cheap check. /spend trusts the decoys first,
	// then corp — so the presented intermediate exhausts the budget before corp.
	reg.SetService("prod", "ok", mtlsHost, []*x509.Certificate{corp.cert})
	reg.SetService("evil", "spend", mtlsHost, append(append([]*x509.Certificate{}, decoys...), corp.cert))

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

	conn, err := tls.Dial("tcp", sub.HTTPSAddr(), &tls.Config{
		ServerName:         mtlsHost,
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2"},
		Certificates:       []tls.Certificate{clientCert},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	cc, err := (&http2.Transport{}).NewClientConn(conn)
	if err != nil {
		t.Fatalf("h2 conn: %v", err)
	}

	// Open the sibling stream first; it returns at the 200 headers and leaves the
	// backend blocked, so the stream is open across the refusal below.
	okReq, _ := http.NewRequest("GET", "https://"+mtlsHost+"/ok", nil)
	okResp, err := cc.RoundTrip(okReq)
	if err != nil {
		t.Fatalf("sibling stream roundtrip: %v", err)
	}
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("sibling stream status = %d, want 200", okResp.StatusCode)
	}

	// The refusal: its budget is spent, so the gate adds Connection: close.
	spendReq, _ := http.NewRequest("GET", "https://"+mtlsHost+"/spend", nil)
	spendResp, err := cc.RoundTrip(spendReq)
	if err != nil {
		t.Fatalf("refused stream roundtrip errored instead of returning 403: %v", err)
	}
	if spendResp.StatusCode != http.StatusForbidden {
		t.Fatalf("refused stream status = %d, want 403", spendResp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, spendResp.Body)
	spendResp.Body.Close()

	// Now let the sibling finish; it must deliver its whole body, proving the
	// connection was not torn down under it.
	close(release)
	body, err := io.ReadAll(okResp.Body)
	okResp.Body.Close()
	if err != nil {
		t.Fatalf("sibling stream body read errored (connection was cut): %v", err)
	}
	if string(body) != "start-end" {
		t.Fatalf("sibling stream body = %q, want %q", body, "start-end")
	}
}

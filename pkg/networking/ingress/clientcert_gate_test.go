package ingress

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
	"golang.org/x/net/http2"
)

// --- mTLS test material -----------------------------------------------------

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T, cn string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// clientCert mints a client-auth leaf signed by the CA.
func (ca *testCA) clientCert(t *testing.T, cn string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// --- harness ----------------------------------------------------------------

const (
	mtlsHost = "app.example.com" // has a client-CA pool
	openHost = "pub.example.com" // TLS host with no client-CA pool
)

type gateHarness struct {
	sub    *Subsystem
	reg    *ClientCARegistry
	router *Router
	port   int
	addr   string
}

// newGateHarness starts an HTTPS ingress with a client-CA pool on mtlsHost and
// none on openHost. Both hosts route to a backend that returns 200.
func newGateHarness(t *testing.T, ca *testCA) *gateHarness {
	t.Helper()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	t.Cleanup(backend.Close)
	bhost, bport, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	port, _ := strconv.Atoi(bport)

	store := acme.NewMemCertStore()
	for _, h := range []string{mtlsHost, openHost} {
		crt, key := generateSelfSignedCert(t, h)
		if err := store.Set(context.Background(), h, crt, key); err != nil {
			t.Fatal(err)
		}
	}

	r := NewRouter()
	r.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "api", Port: port, RequireClientCert: true},
		{Host: openHost, Namespace: "prod", Service: "pub", Port: port},
	})
	reg := NewClientCARegistry()
	reg.SetService("prod", "api", mtlsHost, []*x509.Certificate{ca.cert})

	sub, err := New(Config{
		TakeConn:   takeNone,
		Router:     r,
		Challenges: NewMemChallengeStore(),
		Certs:      NewCertLoader(store),
		ClientCAs:  reg,
		HTTPAddr:   "127.0.0.1:0",
		HTTPSAddr:  "127.0.0.1:0",
		UpstreamResolver: FuncResolver(func(ns, svc string, p int) (string, bool) {
			return net.JoinHostPort(bhost, strconv.Itoa(port)), true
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
	return &gateHarness{sub: sub, reg: reg, router: r, port: port, addr: sub.HTTPSAddr()}
}

func (h *gateHarness) dial(t *testing.T, sni, proto string, cert *tls.Certificate) (*tls.Conn, error) {
	cfg := &tls.Config{
		ServerName:         sni,
		InsecureSkipVerify: true,
		NextProtos:         []string{proto},
	}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	return tls.Dial("tcp", h.addr, cfg)
}

// h1 sends one HTTP/1.1 request over conn with an explicit Host and returns the
// status. keepAlive leaves the connection open for reuse.
func h1(t *testing.T, conn net.Conn, host string, keepAlive bool) int {
	t.Helper()
	return h1Resp(t, conn, host, keepAlive).StatusCode
}

// h1Resp is h1 but returns the parsed response, so callers can inspect headers
// (resp.Close reflects a Connection: close sent by the server).
func h1Resp(t *testing.T, conn net.Conn, host string, keepAlive bool) *http.Response {
	t.Helper()
	hdr := "close"
	if keepAlive {
		hdr = "keep-alive"
	}
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: %s\r\n\r\n", host, hdr); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// --- tests ------------------------------------------------------------------

// A valid client certificate on the matching SNI is served (both protocols).
func TestClientCert_ValidCertAccepted(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	cert := ca.clientCert(t, "client")

	t.Run("h2", func(t *testing.T) {
		conn, err := h.dial(t, mtlsHost, "h2", &cert)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if got := h2Status(t, conn, mtlsHost); got != 200 {
			t.Fatalf("status = %d, want 200", got)
		}
	})
	t.Run("h1", func(t *testing.T) {
		conn, err := h.dial(t, mtlsHost, "http/1.1", &cert)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if got := h1(t, conn, mtlsHost, false); got != 200 {
			t.Fatalf("status = %d, want 200", got)
		}
	})
}

// A connection whose SNI host has no CA pool (so the handshake asks for no
// certificate), but whose request Host is the mTLS host, must be refused with
// 421 — authorization is against the Host, not the SNI.
func TestClientCert_SNIMismatchNoCertRefused(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)

	t.Run("h2", func(t *testing.T) {
		conn, err := h.dial(t, openHost, "h2", nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if got := h2Status(t, conn, mtlsHost); got != 421 {
			t.Fatalf("status = %d, want 421", got)
		}
	})
	t.Run("h1", func(t *testing.T) {
		conn, err := h.dial(t, openHost, "http/1.1", nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if got := h1(t, conn, mtlsHost, false); got != 421 {
			t.Fatalf("status = %d, want 421", got)
		}
	})
}

// A cert from the wrong CA, presented over a no-pool SNI to the mTLS Host, is
// refused (the gate verifies against the Host's pool).
func TestClientCert_WrongCARefused(t *testing.T) {
	ca := newTestCA(t, "ca")
	other := newTestCA(t, "other")
	h := newGateHarness(t, ca)
	wrong := other.clientCert(t, "client")

	for _, proto := range []string{"h2", "http/1.1"} {
		t.Run(proto, func(t *testing.T) {
			conn, err := h.dial(t, openHost, proto, &wrong)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			got := status(t, conn, proto, mtlsHost)
			if got != 421 {
				t.Fatalf("status = %d, want 421", got)
			}
		})
	}
}

// Presenting no SNI at all must not reach an mTLS Host unauthenticated.
func TestClientCert_NoSNIRefused(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	cert := ca.clientCert(t, "client")

	for _, proto := range []string{"h2", "http/1.1"} {
		t.Run(proto, func(t *testing.T) {
			conn, err := h.dial(t, "", proto, &cert)
			if err != nil {
				return // handshake refused (no default server cert) — also safe
			}
			defer conn.Close()
			if got := status(t, conn, proto, mtlsHost); got == 200 {
				t.Fatalf("no-SNI request to mTLS host was served (status 200)")
			}
		})
	}
}

// A CA swapped under a live connection: the certificate verified at handshake
// no longer verifies against the new pool, so later requests on the SAME
// connection are refused (403, since SNI still matches the Host).
func TestClientCert_CASwapRejectsLiveConnection(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	cert := ca.clientCert(t, "client")

	t.Run("h1", func(t *testing.T) {
		conn, err := h.dial(t, mtlsHost, "http/1.1", &cert)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		if got := h1(t, conn, mtlsHost, true); got != 200 {
			t.Fatalf("pre-swap status = %d, want 200", got)
		}
		h.reg.SetService("prod", "api", mtlsHost, []*x509.Certificate{newTestCA(t, "ca2").cert})
		resp := h1Resp(t, conn, mtlsHost, true)
		if resp.StatusCode != 403 {
			t.Fatalf("post-swap status = %d, want 403", resp.StatusCode)
		}
		// The 403 must close the connection so a stuck client (one asked for
		// no cert at handshake) reopens and is asked again.
		if !resp.Close {
			t.Fatal("403 did not set Connection: close")
		}
	})
	t.Run("h2", func(t *testing.T) {
		ca := newTestCA(t, "ca")
		h := newGateHarness(t, ca)
		cert := ca.clientCert(t, "client")
		conn, err := h.dial(t, mtlsHost, "h2", &cert)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		cc, err := (&http2.Transport{}).NewClientConn(conn)
		if err != nil {
			t.Fatalf("h2 conn: %v", err)
		}
		if got := h2Do(t, cc, mtlsHost); got != 200 {
			t.Fatalf("pre-swap status = %d, want 200", got)
		}
		h.reg.SetService("prod", "api", mtlsHost, []*x509.Certificate{newTestCA(t, "ca2").cert})
		if got := h2Do(t, cc, mtlsHost); got != 403 {
			t.Fatalf("post-swap status = %d, want 403", got)
		}
	})
}

// A protected service's allowCidrs is matched before client-cert handling, on
// the route resolved from the request Host and against the real TCP peer, so a
// peer outside the list is refused regardless of SNI.
func TestClientCert_AllowCIDRsBlocksMismatch(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	block := mustCIDR(t, "10.0.0.0/8") // excludes the 127.0.0.1 test client
	h.router.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "api", Port: h.port, RequireClientCert: true, AllowCIDRs: []*net.IPNet{block}},
		{Host: openHost, Namespace: "prod", Service: "pub", Port: h.port},
	})
	conn, err := h.dial(t, openHost, "http/1.1", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if got := h1(t, conn, mtlsHost, false); got != 403 {
		t.Fatalf("status = %d, want 403 (blocked by allowCidrs before the gate)", got)
	}
}

// Two mTLS hosts with different CAs: a certificate valid for host B, presented
// over SNI B, must not authorize a request for host A. Guards the gate against
// authorizing on the SNI's pool instead of the Host's.
func TestClientCert_KeyGuardCrossHost(t *testing.T) {
	caA := newTestCA(t, "caA")
	caB := newTestCA(t, "caB")
	h := newGateHarness(t, caA)
	// Make openHost a second mTLS host backed by caB.
	h.reg.SetService("prod", "pub", openHost, []*x509.Certificate{caB.cert})
	h.router.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "api", Port: h.port, RequireClientCert: true},
		{Host: openHost, Namespace: "prod", Service: "pub", Port: h.port, RequireClientCert: true},
	})
	certB := caB.clientCert(t, "clientB")

	for _, proto := range []string{"h2", "http/1.1"} {
		t.Run(proto, func(t *testing.T) {
			conn, err := h.dial(t, openHost, proto, &certB) // SNI B, valid for B
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			if got := status(t, conn, proto, mtlsHost); got == 200 { // Host A
				t.Fatalf("cert for host B authorized a request for host A (status 200)")
			}
		})
	}
}

// Under RequestClientCert the handshake accepts whatever certificate the client
// sends without verifying it, so a wrong-CA cert on the matching SNI reaches
// the gate and must be refused 403 (the SNI matches the Host, so it is not a
// misdirected 421).
func TestClientCert_SNIMatchBadCertForbidden(t *testing.T) {
	ca := newTestCA(t, "ca")
	other := newTestCA(t, "other")
	h := newGateHarness(t, ca)
	wrong := other.clientCert(t, "client")

	for _, proto := range []string{"h2", "http/1.1"} {
		t.Run(proto, func(t *testing.T) {
			conn, err := h.dial(t, mtlsHost, proto, &wrong)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			if got := status(t, conn, proto, mtlsHost); got != 403 {
				t.Fatalf("status = %d, want 403", got)
			}
		})
	}
}

// A host with both a clientCert route and a plain route beside it: the plain
// route still needs a certificate trusted by one of the host's CAs, as it did
// before (the whole host required a cert when the handshake verified per-SNI).
// Enabling clientCert on one service must not open a plain route next to it. No
// cert -> both refused; a cert valid for the host's CA -> both served.
func TestClientCert_SiblingRouteNeedsCert(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	h.router.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "api", Port: h.port, Path: "/secure", RequireClientCert: true},
		{Host: mtlsHost, Namespace: "prod", Service: "pubapi", Port: h.port, Path: "/"},
		{Host: openHost, Namespace: "prod", Service: "pub", Port: h.port},
	})

	// 403 closes the connection, so use a fresh one per request.
	cert := ca.clientCert(t, "client")
	cases := []struct {
		path     string
		withCert bool
		want     int
	}{
		{"/", false, 403},       // plain route on a mixed host still needs a cert
		{"/secure", false, 403}, // clientCert route without a cert
		{"/", true, 200},        // plain route served with a valid cert
		{"/secure", true, 200},  // clientCert route served with a valid cert
	}
	for _, c := range cases {
		var presented *tls.Certificate
		if c.withCert {
			presented = &cert
		}
		conn, err := h.dial(t, mtlsHost, "http/1.1", presented)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if got := h1Path(t, conn, mtlsHost, c.path, false); got != c.want {
			t.Errorf("path %q withCert=%v = %d, want %d", c.path, c.withCert, got, c.want)
		}
		conn.Close()
	}
}

// Concurrent HTTP/2 streams on one connection all authorize correctly while
// sharing a single verification (exercised under -race). Guards the shared
// per-connection cache against data races and lost results.
func TestClientCert_ConcurrentStreamsShareVerification(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	cert := ca.clientCert(t, "client")
	conn, err := h.dial(t, mtlsHost, "h2", &cert)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	cc, err := (&http2.Transport{}).NewClientConn(conn)
	if err != nil {
		t.Fatalf("h2 conn: %v", err)
	}
	const n = 16
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, _ := http.NewRequest("GET", "https://"+mtlsHost+"/", nil)
			resp, err := cc.RoundTrip(req)
			if err != nil {
				codes[i] = -1
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	for i, code := range codes {
		if code != 200 {
			t.Fatalf("stream %d status = %d, want 200", i, code)
		}
	}
}

// A clientCert host must not resume TLS sessions. A resumed session carries the
// certificate (or none) from when it was first established, so resumption would
// let a client that later presents a valid cert — or one whose CA rotated — be
// judged on a stale handshake. ConfigFor sets SessionTicketsDisabled on these
// hosts; assert a second connection never resumes but is still served.
func TestClientCert_NoResumptionOnClientCertHost(t *testing.T) {
	ca := newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	cert := ca.clientCert(t, "client")
	cache := tls.NewLRUClientSessionCache(8)
	dial := func() *tls.Conn {
		c, err := tls.Dial("tcp", h.addr, &tls.Config{
			ServerName:         mtlsHost,
			InsecureSkipVerify: true,
			NextProtos:         []string{"http/1.1"},
			Certificates:       []tls.Certificate{cert},
			ClientSessionCache: cache,
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return c
	}
	c1 := dial()
	if got := h1(t, c1, mtlsHost, false); got != 200 {
		t.Fatalf("first handshake status = %d, want 200", got)
	}
	c1.Close()
	c2 := dial()
	defer c2.Close()
	if c2.ConnectionState().DidResume {
		t.Fatal("clientCert host resumed a session; SessionTicketsDisabled not honored")
	}
	if got := h1(t, c2, mtlsHost, false); got != 200 {
		t.Fatalf("second handshake status = %d, want 200", got)
	}
}

// The certificate cap bounds the gate's per-request cost. A client padding the
// Certificate message with decoys is rejected before any chain-building — even
// when a cert that WOULD verify is in the message, so the padding neither costs
// nor buys anything.
func TestVerifyClientChain_DecoyCapBounded(t *testing.T) {
	ca := newTestCA(t, "root")
	valid, _ := signCert(t, clientLeafTmpl("ok"), ca.cert, ca.key)

	// A valid leaf plus more decoys than the cap: without the cap the leaf would
	// verify and the decoys would be ignored as unused intermediates; the cap
	// refuses the over-long message outright.
	trusted := []*x509.Certificate{ca.cert}
	overCap := []*x509.Certificate{valid}
	for i := 0; i <= maxClientChainCerts; i++ {
		overCap = append(overCap, newTestCA(t, fmt.Sprintf("decoy-%d", i)).cert)
	}
	if ok, _ := verifyClientChain(ca.pool, trusted, overCap, nil); ok {
		t.Fatal("over-cap chain accepted (cap not enforced)")
	}

	const n = 2000
	t0 := time.Now()
	for i := 0; i < n; i++ {
		verifyClientChain(ca.pool, trusted, []*x509.Certificate{valid}, nil)
	}
	validNs := time.Since(t0).Nanoseconds() / n
	t1 := time.Now()
	for i := 0; i < n; i++ {
		verifyClientChain(ca.pool, trusted, overCap, nil)
	}
	paddedNs := time.Since(t1).Nanoseconds() / n
	t.Logf("verifyClientChain: valid=%dns/op over-cap(%d certs)=%dns/op", validNs, len(overCap), paddedNs)
}

// h1Path is h1 for an explicit request path (h1 always uses "/").
func h1Path(t *testing.T, conn net.Conn, host, path string, keepAlive bool) int {
	t.Helper()
	hdr := "close"
	if keepAlive {
		hdr = "keep-alive"
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: %s\r\n\r\n", path, host, hdr); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// verifyClientChain is the authorization primitive. These lock down its
// checks: client-auth EKU, validity window, and that intermediates must
// actually chain to the pool. trusted seeds the intermediate pre-filter, as the
// registry supplies it in production.
func TestVerifyClientChain(t *testing.T) {
	ca := newTestCA(t, "root")
	trusted := []*x509.Certificate{ca.cert}

	t.Run("empty", func(t *testing.T) {
		if ok, _ := verifyClientChain(ca.pool, trusted, nil, nil); ok {
			t.Fatal("empty chain accepted")
		}
	})
	t.Run("valid", func(t *testing.T) {
		leaf, _ := signCert(t, clientLeafTmpl("ok"), ca.cert, ca.key)
		if ok, _ := verifyClientChain(ca.pool, trusted, []*x509.Certificate{leaf}, nil); !ok {
			t.Fatal("valid client cert rejected")
		}
	})
	t.Run("wrong EKU (serverAuth)", func(t *testing.T) {
		tmpl := clientLeafTmpl("srv")
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		leaf, _ := signCert(t, tmpl, ca.cert, ca.key)
		if ok, _ := verifyClientChain(ca.pool, trusted, []*x509.Certificate{leaf}, nil); ok {
			t.Fatal("server-auth cert accepted for client auth")
		}
	})
	t.Run("expired", func(t *testing.T) {
		tmpl := clientLeafTmpl("old")
		tmpl.NotBefore = time.Now().Add(-48 * time.Hour)
		tmpl.NotAfter = time.Now().Add(-24 * time.Hour)
		leaf, _ := signCert(t, tmpl, ca.cert, ca.key)
		if ok, _ := verifyClientChain(ca.pool, trusted, []*x509.Certificate{leaf}, nil); ok {
			t.Fatal("expired cert accepted")
		}
	})
	t.Run("intermediate", func(t *testing.T) {
		interTmpl := &x509.Certificate{
			Subject:               pkix.Name{CommonName: "intermediate"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		inter, interKey := signCert(t, interTmpl, ca.cert, ca.key)
		leaf, _ := signCert(t, clientLeafTmpl("viainter"), inter, interKey)
		if ok, _ := verifyClientChain(ca.pool, trusted, []*x509.Certificate{leaf}, nil); ok {
			t.Fatal("leaf accepted without its intermediate")
		}
		if ok, _ := verifyClientChain(ca.pool, trusted, []*x509.Certificate{leaf, inter}, nil); !ok {
			t.Fatal("leaf rejected with its intermediate offered")
		}
	})
}

func pemCert(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func clientLeafTmpl(cn string) *x509.Certificate {
	return &x509.Certificate{
		Subject:     pkix.Name{CommonName: cn},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
}

func signCert(t *testing.T, tmpl, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl.SerialNumber == nil {
		tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, key
}

// --- protocol helpers -------------------------------------------------------

func status(t *testing.T, conn net.Conn, proto, host string) int {
	t.Helper()
	if proto == "h2" {
		return h2Status(t, conn, host)
	}
	return h1(t, conn, host, false)
}

func h2Status(t *testing.T, conn net.Conn, host string) int {
	t.Helper()
	cc, err := (&http2.Transport{}).NewClientConn(conn)
	if err != nil {
		t.Fatalf("h2 conn: %v", err)
	}
	return h2Do(t, cc, host)
}

func h2Do(t *testing.T, cc *http2.ClientConn, host string) int {
	t.Helper()
	req, _ := http.NewRequest("GET", "https://"+host+"/", nil)
	resp, err := cc.RoundTrip(req)
	if err != nil {
		t.Fatalf("h2 roundtrip: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

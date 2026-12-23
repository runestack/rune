package ingress

import (
	"bufio"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
)

// --- handshake helpers ---------------------------------------------------------

func mkCert(t testing.TB, tmpl, parent *x509.Certificate, pub crypto.PublicKey, signer crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func caTmpl(cn string, i int) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber: big.NewInt(int64(1000 + i)), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
		SubjectKeyId: []byte{1, 2, 3, 4}, AuthorityKeyId: []byte{1, 2, 3, 4},
		DNSNames: []string{fmt.Sprintf("d%d.x", i)},
	}
}

func p521k() crypto.Signer { k, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader); return k }
func p384k() crypto.Signer { k, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader); return k }
func p256k() crypto.Signer { k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader); return k }

func vdial(h *gateHarness, sni, proto string, v uint16, cert *tls.Certificate, cache tls.ClientSessionCache) (*tls.Conn, error) {
	c := &tls.Config{ServerName: sni, InsecureSkipVerify: true, NextProtos: []string{proto}, MinVersion: v, MaxVersion: v, ClientSessionCache: cache}
	if cert != nil {
		c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
	}
	return tls.Dial("tcp", h.addr, c)
}

func rawReq(c *tls.Conn, s string) string {
	fmt.Fprint(c, s)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	r, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "err:" + err.Error()
	}
	b, _ := io.ReadAll(r.Body)
	return fmt.Sprintf("%d %q close=%v", r.StatusCode, strings.TrimSpace(string(b)), r.Close)
}

var tlsVersions = []uint16{tls.VersionTLS12, tls.VersionTLS13}

// TestClientCert_MismatchMatrix sweeps SNI / Host / path / certificate
// combinations over HTTP/1.1 and HTTP/2: no protected route may be served
// without a certificate valid for that route's own service. The only 200s
// allowed are the public host, the good cert on /secure, and evil's own cert on
// /evil (evil/api is a second clientCert service on the same host with a
// different CA — so this also guards per-service isolation on a shared host).
func TestClientCert_MismatchMatrix(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "ca") // same CN, different keys
	h := newGateHarness(t, ca)
	h.reg.SetService("evil", "api", mtlsHost, []*x509.Certificate{other.cert})
	h.router.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "api", Port: h.port, Path: "/secure", RequireClientCert: true},
		{Host: mtlsHost, Namespace: "evil", Service: "api", Port: h.port, Path: "/evil", RequireClientCert: true},
		{Host: openHost, Namespace: "prod", Service: "pub", Port: h.port},
	})
	bad := other.clientCert(t, "c")
	hosts := []string{mtlsHost, strings.ToUpper(mtlsHost), mtlsHost + ":443", "." + mtlsHost, mtlsHost + ".", openHost}
	snis := []string{mtlsHost, strings.ToUpper(mtlsHost), openHost, ""}
	paths := []string{"/secure", "/secure/../secure", "//secure", "/evil/../secure", "/securefoo"}
	// A protected route on the mTLS host must never be served here: the only
	// allowed 200s are the public host and anything resolving to /evil (evil's
	// own clientCert route, which a non-evil cert still cannot satisfy).
	protected := func(host, path string) bool {
		return !strings.Contains(host, openHost) && !strings.HasPrefix(path, "/evil")
	}
	n := 0
	for _, v := range tlsVersions {
		for _, sni := range snis {
			for _, hh := range hosts {
				for _, p := range paths {
					n += checkH1NotServed(t, h, v, sni, hh, p, &bad, protected)
				}
			}
		}
	}
	t.Logf("%d h1 combinations checked (none + bad cert), none served a protected route", n)
}

// checkH1NotServed dials with no cert and with badCert, asserts neither serves a
// protected route, and returns how many combinations it ran.
func checkH1NotServed(t *testing.T, h *gateHarness, v uint16, sni, host, path string, badCert *tls.Certificate, protected func(string, string) bool) int {
	t.Helper()
	ran := 0
	for _, c := range []*tls.Certificate{nil, badCert} {
		conn, err := vdial(h, sni, "http/1.1", v, c, nil)
		if err != nil {
			continue
		}
		got := rawReq(conn, fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, host))
		conn.Close()
		ran++
		if strings.HasPrefix(got, "200") && protected(host, path) {
			t.Errorf("SERVED v=%x sni=%q host=%q path=%q badcert=%v: %s", v, sni, host, path, c != nil, got)
		}
	}
	return ran
}

// TestClientCert_MismatchMatrixH2 is the HTTP/2 half: a cert mismatched to the
// route (or none) over either SNI must not serve a protected route, even with
// :authority / Host disagreement.
func TestClientCert_MismatchMatrixH2(t *testing.T) {
	ca, other := newTestCA(t, "ca"), newTestCA(t, "ca")
	h := newGateHarness(t, ca)
	h.reg.SetService("evil", "api", mtlsHost, []*x509.Certificate{other.cert})
	h.router.Apply([]Route{
		{Host: mtlsHost, Namespace: "prod", Service: "api", Port: h.port, Path: "/secure", RequireClientCert: true},
		{Host: mtlsHost, Namespace: "evil", Service: "api", Port: h.port, Path: "/evil", RequireClientCert: true},
		{Host: openHost, Namespace: "prod", Service: "pub", Port: h.port},
	})
	good, bad := ca.clientCert(t, "c"), other.clientCert(t, "c")
	for _, sni := range []string{mtlsHost, openHost} {
		for name, c := range map[string]*tls.Certificate{"none": nil, "bad": &bad, "good": &good} {
			conn, err := vdial(h, sni, "h2", tls.VersionTLS13, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			cc, _ := (&http2.Transport{}).NewClientConn(conn)
			for _, p := range []string{"/secure", "/evil"} {
				code := h2Code(t, cc, mtlsHost+p)
				okGood := c == &good && p == "/secure" && sni == mtlsHost
				okEvil := c == &bad && p == "/evil" && sni == mtlsHost
				if code == 200 && !okGood && !okEvil {
					t.Errorf("h2 SERVED sni=%s cert=%s path=%s", sni, name, p)
				}
			}
			conn.Close()
		}
	}
}

func h2Code(t *testing.T, cc *http2.ClientConn, hostPath string) int {
	t.Helper()
	req, _ := http.NewRequest("GET", "https://"+hostPath, nil)
	r, err := cc.RoundTrip(req)
	if err != nil {
		return -1
	}
	defer r.Body.Close()
	return r.StatusCode
}

// TestClientCert_HugeUnionHandshake: a host whose CA union is too big to encode
// as a CertificateRequest hint must still complete the handshake (we omit the
// hint past a size budget) so a valid client of another service on the host can
// connect; the gate still verifies against the real pool.
func TestClientCert_HugeUnionHandshake(t *testing.T) {
	ca := newTestCA(t, "ca")
	cert := ca.clientCert(t, "c")
	k := p256k()
	mkBundle := func(n, dn int) []*x509.Certificate {
		var out []*x509.Certificate
		for i := 0; i < n; i++ {
			c := caTmpl("x", i)
			c.Subject = pkix.Name{CommonName: fmt.Sprintf("%06d%s", i, strings.Repeat("n", dn))}
			out = append(out, mkCert(t, c, c, k.Public(), k))
		}
		return out
	}
	for _, b := range []struct{ n, dn int }{{100, 60}, {900, 60}, {1, 70000}} {
		h := newGateHarness(t, ca) // prod/api on mtlsHost with ca
		h.reg.SetService("evil", "b", mtlsHost, mkBundle(b.n, b.dn))
		for _, v := range tlsVersions {
			c, err := vdial(h, mtlsHost, "http/1.1", v, &cert, nil)
			if err != nil {
				t.Errorf("UNION n=%d dn=%d v=%x: valid client HANDSHAKE FAILED: %v", b.n, b.dn, v, err)
				continue
			}
			// prod/api's route; the ca-signed cert must verify against prod/api's
			// own pool regardless of the giant union.
			got := rawReq(c, "GET / HTTP/1.1\r\nHost: "+mtlsHost+"\r\n\r\n")
			c.Close()
			if !strings.HasPrefix(got, "200") {
				t.Errorf("UNION n=%d dn=%d v=%x: valid client not served: %s", b.n, b.dn, v, got)
			}
		}
	}
}

// TestClientCert_ResumptionDisabled: a session first established while the host
// asked for no certificate, or with an old cert, must not let a later request
// through on a stale handshake. With resumption disabled on clientCert hosts,
// each reconnect is a fresh handshake and is judged on the spot.
func TestClientCert_ResumptionDisabled(t *testing.T) {
	for _, v := range tlsVersions {
		ca := newTestCA(t, "ca")
		h := newGateHarness(t, ca)
		cert := ca.clientCert(t, "c")
		h.reg.ForgetService("prod", "api") // pool not loaded yet
		cache := tls.NewLRUClientSessionCache(8)
		for i := 0; i < 4; i++ {
			if i == 1 {
				h.reg.SetService("prod", "api", mtlsHost, []*x509.Certificate{ca.cert})
			}
			c, err := vdial(h, mtlsHost, "http/1.1", v, &cert, cache)
			if err != nil {
				t.Fatal(err)
			}
			got := h1(t, c, mtlsHost, false)
			resumed := c.ConnectionState().DidResume
			c.Close()
			// Once the pool is loaded, the valid client is served; a session
			// opened before it was loaded must not be resumed into a verdict.
			if i >= 1 && got != 200 {
				t.Errorf("v=%x attempt=%d: valid client got %d, want 200 (resumed=%v)", v, i, got, resumed)
			}
			if resumed {
				t.Errorf("v=%x attempt=%d: clientCert host resumed a session", v, i)
			}
		}
	}
}

// --- cost measurement -------------------------------------------------------

// meshChain builds n certs where every intermediate shares one key and name but
// differs by SAN (the most expensive shape for the pre-filter); with nc, the leaf
// carries many SANs and each intermediate many excluded-name constraints. None
// chain from a trusted CA, so the pre-filter should drop them before x509.Verify.
func meshChain(t testing.TB, n int, k crypto.Signer, nc bool) []*x509.Certificate {
	t.Helper()
	lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	root := caTmpl("evil", 0)
	lt := clientLeafTmpl("l")
	lt.SerialNumber = big.NewInt(7)
	lt.AuthorityKeyId = []byte{1, 2, 3, 4}
	if nc {
		for i := 0; i < 1500; i++ {
			lt.DNSNames = append(lt.DNSNames, fmt.Sprintf("a%d.b.c", i))
		}
	}
	out := []*x509.Certificate{mkCert(t, lt, root, &lk.PublicKey, k)}
	for i := 1; i < n; i++ {
		c := caTmpl("evil", i)
		if nc {
			for j := 0; j < 160; j++ {
				c.ExcludedDNSDomains = append(c.ExcludedDNSDomains, fmt.Sprintf("z%d.b.c", j))
			}
		}
		out = append(out, mkCert(t, c, c, k.Public(), k))
	}
	return out
}

// TestClientChainCost measures verifyClientChain at the cap against expensive
// decoy shapes (shared key+name, and with name constraints) for several key
// types. The pre-filter must keep every shape well bounded — a client-supplied
// key or set of constraints never reaches x509.Verify.
func TestClientChainCost(t *testing.T) {
	ca := newTestCA(t, "corp ca")
	trusted := []*x509.Certificate{ca.cert}
	keys := map[string]crypto.Signer{"P-256": p256k(), "P-384": p384k(), "P-521": p521k()}
	const bound = 50 * time.Millisecond
	for _, kn := range []string{"P-256", "P-384", "P-521"} {
		for _, nc := range []bool{false, true} {
			certs := meshChain(t, maxClientChainCerts, keys[kn], nc)
			best := time.Hour
			for i := 0; i < 5; i++ {
				t0 := time.Now()
				if ok, _ := verifyClientChain(ca.pool, trusted, certs, nil); ok {
					t.Fatalf("decoy chain unexpectedly verified (%s nc=%v)", kn, nc)
				}
				if d := time.Since(t0); d < best {
					best = d
				}
			}
			t.Logf("cost key=%s nameConstraints=%v certs=%d best=%v", kn, nc, len(certs), best)
			if best > bound {
				t.Errorf("verifyClientChain too slow for %s nc=%v: %v > %v", kn, nc, best, bound)
			}
		}
	}
}

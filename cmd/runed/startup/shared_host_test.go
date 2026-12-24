package startup

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Services that spell one host differently share its owner: the oldest
// one's cert is served, written once, and the other's when it goes.
func TestSharedHost_SpellingsOfAHostShareOneOwner(t *testing.T) {
	first, firstKey := selfSigned(t, manualHost, 1)
	second, secondKey := selfSigned(t, manualHost, 2)
	for _, spelling := range []string{"API.Example.com", ".api.example.com", "api.example.com:443"} {
		t.Run(spelling, func(t *testing.T) {
			a, b := exposed("a", "/a", manualMode("a-tls")), exposed("b", "/b", manualMode("b-tls"))
			a.Expose.Host = spelling
			h := openManualTLS(t, a, b)
			h.put("a-tls", first, firstKey)
			h.put("b-tls", second, secondKey)
			stop := h.start(nil)
			h.wait(5)
			h.served(first, "the oldest one's")
			assert.EqualValues(t, 1, h.certs.writes.Load(), "both services wrote the host's cert")
			stop()
			h.start(nil)
			h.wait(2)
			h.served(first, "the oldest one's, after a restart")
			require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "a"))
			h.wait(2)
			h.served(second, "once the oldest one is gone")
		})
	}
}

// Nor does ACME issue for a host that has a manual cert under another
// spelling, or again when its service only changes the spelling.
func TestSharedHost_ACMEKnowsEverySpelling(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	manual, manualKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour) // ACME would renew it
	iss := &countingIssuer{cert: issued, key: issuedKey}
	web := exposed("web", "/", acmeMode)
	web.Expose.Host = "API.Example.com"
	h := openManualTLS(t, exposed("api", "/api", manualMode("tls")), web)
	h.put("tls", manual, manualKey)
	h.start(iss)
	h.wait(20)
	h.served(manual, "a usable manual cert")
	assert.Zero(t, iss.calls.Load())

	h.drop("tls")
	require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 }, 10*time.Second, time.Millisecond)
	h.change("web", func(s *types.Service) { s.Expose.Host = manualHost })
	h.wait(20)
	h.served(issued, "with the spelling changed")
	assert.EqualValues(t, 1, iss.calls.Load())
	assert.Empty(t, h.logs.matching("ACME request dropped"))
}

// clientCA returns a CA's cert and a client cert that it signed.
func clientCA(t *testing.T) (caPEM string, client tls.Certificate) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		return k
	}
	caKey, leafKey := newKey(), newKey()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "client CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "client"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// listen serves the harness's routes over HTTPS, and returns the address.
func (h *manualTLS) listen() string {
	h.t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h.t.Cleanup(backend.Close)
	target := strings.TrimPrefix(backend.URL, "http://")
	sub, err := ingress.New(ingress.Config{
		Router: h.router, Certs: h.loader, ClientCAs: h.cas, Challenges: ingress.NewMemChallengeStore(),
		HTTPAddr: "127.0.0.1:0", HTTPSAddr: "127.0.0.1:0",
		UpstreamResolver: ingress.FuncResolver(func(string, string, int) (string, bool) { return target, true }),
		TakeConn:         func(net.Conn) bool { return false },
		Logger:           log.NewLogger(log.WithOutput(&warnLog{})),
	})
	require.NoError(h.t, err)
	require.NoError(h.t, sub.Start(context.Background()))
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sub.Stop(ctx)
	})
	return sub.HTTPSAddr()
}

// get requests path on a new connection, with client's cert if it has one.
// It returns the status, or 0 on an error, and the host's cert.
func get(addr, path string, client *tls.Certificate) (status int, served []byte) {
	cfg := &tls.Config{ServerName: manualHost, InsecureSkipVerify: true} // the test compares the cert itself
	if client != nil {
		cfg.Certificates = []tls.Certificate{*client}
	}
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "https://"+addr+path, nil)
	if err != nil {
		return 0, nil
	}
	req.Host = manualHost
	resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, nil
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.TLS.PeerCertificates[0].Raw
}

// A host that requires a client cert does so through every change of whose
// cert it serves, and goes on accepting the clients that have one.
func TestSharedHost_AChangeOfOwnerKeepsTheClientCertRequired(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	first, firstKey := selfSignedFor(t, manualHost, 2, 7*24*time.Hour) // ACME would renew these two
	second, secondKey := selfSignedFor(t, manualHost, 3, 7*24*time.Hour)
	caPEM, client := clientCA(t)

	gate := exposed("gate", "/", acmeMode)
	gate.Expose.ClientCert = &types.ExposeClientCert{CASecret: "clients"}
	h := openManualTLS(t, gate)
	require.NoError(t, h.secrets.Create(context.Background(), &types.Secret{
		Name: "clients", Namespace: "prod", Type: "static", Data: map[string]string{"ca.crt": caPEM},
	}))
	h.put("gate-tls", second, secondKey)
	h.start(&countingIssuer{cert: issued, key: issuedKey})
	addr := h.listen()
	serves := func(want []byte, msg string) {
		t.Helper()
		require.Eventually(t, func() bool {
			status, got := get(addr, "/", &client)
			return status == http.StatusOK && bytes.Equal(got, certDER(t, want))
		}, 10*time.Second, time.Millisecond, msg)
	}
	serves(issued, "ACME's")

	var admitted, refused, turnedAway atomic.Int64
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
			}
			for _, path := range []string{"/", "/a"} {
				if status, _ := get(addr, path, nil); status == http.StatusForbidden {
					refused.Add(1)
				} else {
					admitted.Add(1)
				}
			}
			if status, _ := get(addr, "/", &client); status != http.StatusOK {
				turnedAway.Add(1)
			}
		}
	}()
	step := func(want []byte, msg string, change func()) {
		t.Helper()
		seen := refused.Load()
		change()
		serves(want, msg)
		require.Eventually(t, func() bool { return refused.Load() > seen+4 }, 10*time.Second, time.Millisecond)
	}
	step(first, "a manual service added", func() {
		h.put("a-tls", first, firstKey)
		h.add(exposed("a", "/a", manualMode("a-tls")))
	})
	step(issued, "its secret goes bad", func() { h.put("a-tls", first, secondKey) })
	step(second, "the ACME service moves to a manual cert", func() {
		h.change("gate", func(s *types.Service) { s.Expose.TLS = manualMode("gate-tls") })
	})
	step(first, "the older manual cert is good again", func() { h.put("a-tls", first, firstKey) })
	step(second, "its service is deleted", func() {
		require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "a"))
	})
	step(issued, "back to ACME, with the host spelled differently", func() {
		h.change("gate", func(s *types.Service) { s.Expose.TLS, s.Expose.Host = acmeMode, "API.Example.com" })
	})
	close(done)
	<-stopped
	assert.Zero(t, admitted.Load(), "requests without a client cert that were not refused")
	assert.Zero(t, turnedAway.Load(), "requests with a client cert that failed")
}

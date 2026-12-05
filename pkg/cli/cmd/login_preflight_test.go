package cmd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// selfSignedTLSListener serves a self-signed P-256 cert for 127.0.0.1 and
// drives the server side of each handshake, so a client sees the certificate.
func selfSignedTLSListener(t *testing.T) net.Listener {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "rune-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if tc, ok := c.(*tls.Conn); ok {
				_ = tc.Handshake()
			}
			_ = c.Close()
		}
	}()
	return ln
}

// Logging in to a self-signed TLS server fails well within the 30s dial budget
// (the preflight catches the cert) and prints the trust hint. This guards the
// headline wiring end to end: disable the preflight and it blocks ~30s;
// drop loginConnectError's cert branch and it loses `rune context trust`.
func TestLoginUntrustedCertFastHint(t *testing.T) {
	ln := selfSignedTLSListener(t)
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--server", "grpcs://" + ln.Addr().String(), "--token", "x"})

	start := time.Now()
	err := cmd.Execute()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected login to fail against an untrusted self-signed server")
	}
	if elapsed > 10*time.Second {
		t.Errorf("login did not fail fast (took %s): preflight not wired?", elapsed)
	}
	if !strings.Contains(err.Error(), "context trust prod") {
		t.Errorf("error lacks the trust hint: %v", err)
	}
}

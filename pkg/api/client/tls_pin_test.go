package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParsePin(t *testing.T) {
	good := "sha256:" + hex.EncodeToString(make([]byte, 32))
	if _, err := parsePin(good); err != nil {
		t.Fatalf("valid pin rejected: %v", err)
	}
	for _, bad := range []string{"", "sha256:", "nope:" + hex.EncodeToString(make([]byte, 32)), "sha256:zz", "sha256:" + hex.EncodeToString(make([]byte, 16))} {
		if _, err := parsePin(bad); err == nil {
			t.Errorf("bad pin %q accepted", bad)
		}
	}
}

func TestSPKIMatches(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "x"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	if !spkiMatches(cert, sum[:]) {
		t.Fatal("matching SPKI did not match")
	}
	wrong := sum
	wrong[0] ^= 0xff
	if spkiMatches(cert, wrong[:]) {
		t.Fatal("wrong SPKI matched")
	}
}

// A ClientOptions with a pin builds without error; a malformed pin fails at
// construction rather than silently falling back to no verification.
func TestNewClient_BadPinFailsClosed(t *testing.T) {
	_, err := NewClient(&ClientOptions{Address: "127.0.0.1:1", UseTLS: true, TLSPinSHA256: "sha256:zz", DialTimeout: time.Second})
	if err == nil {
		t.Fatal("a malformed pin was accepted")
	}
}

func TestIsCertUntrusted(t *testing.T) {
	trusted := []error{
		fmt.Errorf("dial: %w", x509.UnknownAuthorityError{}),
		errors.New("connection error: desc = transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority"),
	}
	for _, e := range trusted {
		if !IsCertUntrusted(e) {
			t.Errorf("want untrusted-cert for: %v", e)
		}
	}
	notCert := []error{
		nil,
		errors.New("connection refused"),
		errors.New("context deadline exceeded"),
		// The pin path reports a mismatch with its own clear message, which is
		// a distinct error, not an untrusted-cert classification.
		errors.New("tls pin: server certificate fingerprint does not match the pinned value"),
	}
	for _, e := range notCert {
		if IsCertUntrusted(e) {
			t.Errorf("wrongly classified as untrusted-cert: %v", e)
		}
	}
}

// PreflightServerCert against a self-signed TLS server (system roots) returns
// the real cert error at once, classified as untrusted — the fast path login
// uses instead of gRPC's 30s handshake retry. The short budget guards against
// a regression that lets it block.
func TestPreflightServerCert_Untrusted(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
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
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if tc, ok := c.(*tls.Conn); ok {
				_ = tc.Handshake() // drive the server side so the client sees the cert
			}
			_ = c.Close()
		}
	}()

	start := time.Now()
	err = PreflightServerCert(ln.Addr().String(), "", 20*time.Second)
	if err == nil {
		t.Fatal("expected a TLS verification error against a self-signed server")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("preflight did not fail fast (took %s)", elapsed)
	}
	if !IsCertUntrusted(err) {
		t.Fatalf("preflight error not classified as untrusted cert: %v", err)
	}
}

func TestIsCertHostnameMismatch(t *testing.T) {
	hm := fmt.Errorf("dial: %w", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "wrong.example"})
	if !IsCertHostnameMismatch(hm) {
		t.Error("HostnameError not recognised as a mismatch")
	}
	if IsCertUntrusted(hm) {
		t.Error("a hostname mismatch must not be classified as untrusted (would wrongly advise pinning)")
	}
	// gRPC flattens the HostnameError to a string; all three forms must still
	// read as a mismatch, not as an untrusted cert.
	for _, flat := range []error{
		errors.New("x509: certificate is valid for a.com, not b.com"),
		errors.New("x509: cannot validate certificate for 10.0.0.1 because it doesn't contain any IP SANs"),
		errors.New("x509: certificate is not valid for any names, but wanted to match host"),
	} {
		if !IsCertHostnameMismatch(flat) || IsCertUntrusted(flat) {
			t.Errorf("flattened hostname-mismatch string misclassified: %v", flat)
		}
	}
	ua := fmt.Errorf("dial: %w", x509.UnknownAuthorityError{})
	if IsCertHostnameMismatch(ua) || !IsCertUntrusted(ua) {
		t.Error("unknown authority misclassified")
	}
}

// A non-certificate handshake failure (here, a plain TCP server that speaks no
// TLS) must not be classified as a cert problem — loginDial relies on that to
// fall through to the real proxy-aware gRPC dial instead of failing fast.
func TestPreflightNonCertErrorNotFatal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	err = PreflightServerCert(ln.Addr().String(), "", 2*time.Second)
	if err == nil {
		t.Fatal("expected a handshake error against a plain TCP listener")
	}
	if IsCertUntrusted(err) || IsCertHostnameMismatch(err) {
		t.Fatalf("a non-cert handshake error was classified as a cert problem (would be fatal): %v", err)
	}
}

// A trusted handshake (pin added to the preflight's roots) returns nil.
func TestPreflightServerCert_Trusted(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		Subject:               pkix.Name{CommonName: "rune-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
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
	if err := PreflightServerCert(ln.Addr().String(), caFile, 10*time.Second); err != nil {
		t.Fatalf("trusted cert rejected by preflight: %v", err)
	}
}

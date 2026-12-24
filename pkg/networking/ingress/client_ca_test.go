package ingress

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
)

func TestClientCARegistry_ConfigFor(t *testing.T) {
	ca := newTestCA(t, "ca")
	reg := NewClientCARegistry()
	reg.SetService("prod", "api", "Api.Example.com", []*x509.Certificate{ca.cert}) // mixed case → normalized

	base := &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, nil },
		MinVersion:     tls.VersionTLS12,
	}

	// Host with a clientCert route → request a cert, offer the union, carry
	// the server cert over. Trust is decided per request, not here, so the
	// handshake only requests (does not require+verify) the certificate.
	cfg := reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "api.example.com"}, base)
	if cfg == nil {
		t.Fatal("expected a per-SNI config for a host with a clientCert route")
	}
	if cfg.ClientAuth != tls.RequestClientCert {
		t.Errorf("ClientAuth = %v, want RequestClientCert", cfg.ClientAuth)
	}
	if cfg.ClientCAs == nil {
		t.Error("union pool not wired as the acceptable-CA hint")
	}
	if cfg.GetCertificate == nil {
		t.Error("server-cert GetCertificate must be carried into the clone")
	}
	if base.ClientAuth != tls.NoClientCert {
		t.Error("base config must not be mutated")
	}

	// Host with no clientCert route → nil (TLS keeps base, no client auth).
	if reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "other.example.com"}, base) != nil {
		t.Error("host with no clientCert route should yield nil")
	}

	// ForgetService removes the only service on the host → nil.
	reg.ForgetService("prod", "api")
	if reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "api.example.com"}, base) != nil {
		t.Error("after ForgetService, host should yield nil")
	}
}

func TestClientCARegistry_NilSafe(t *testing.T) {
	var reg *ClientCARegistry
	if reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "x"}, &tls.Config{}) != nil {
		t.Error("nil registry ConfigFor must be nil-safe")
	}
	if reg.HasServicePool("n", "s") {
		t.Error("nil registry HasServicePool must be false")
	}
	if reg.VerifyService("n", "s", nil) {
		t.Error("nil registry VerifyService must be false")
	}
	reg.ForgetService("n", "s") // must not panic
}

func TestClientCARegistry_HasServicePool(t *testing.T) {
	ca := newTestCA(t, "ca")
	reg := NewClientCARegistry()
	if reg.HasServicePool("prod", "api") {
		t.Error("empty registry HasServicePool should be false")
	}
	reg.SetService("prod", "api", "api.example.com", []*x509.Certificate{ca.cert})
	if !reg.HasServicePool("prod", "api") {
		t.Error("HasServicePool should find a registered service")
	}
	reg.ForgetService("prod", "api")
	if reg.HasServicePool("prod", "api") {
		t.Error("HasServicePool false after ForgetService")
	}
}

// Two services share a host with different CAs. Each service trusts only its
// own CA — the other's CA, though present in the host's handshake union, never
// authorizes a request to the first. This is the property that makes a shared
// host safe without a host-level owner.
func TestClientCARegistry_PerServiceIsolationOnSharedHost(t *testing.T) {
	caA := newTestCA(t, "a")
	caB := newTestCA(t, "b")
	reg := NewClientCARegistry()
	reg.SetService("prod", "a", "shared.example.com", []*x509.Certificate{caA.cert})
	reg.SetService("prod", "b", "shared.example.com", []*x509.Certificate{caB.cert})

	leafA := caA.clientCert(t, "client-a").Leaf
	leafB := caB.clientCert(t, "client-b").Leaf

	if !reg.VerifyService("prod", "a", []*x509.Certificate{leafA}) {
		t.Error("service a must trust its own CA")
	}
	if reg.VerifyService("prod", "a", []*x509.Certificate{leafB}) {
		t.Error("service a must NOT trust service b's CA (even on a shared host)")
	}
	if !reg.VerifyService("prod", "b", []*x509.Certificate{leafB}) {
		t.Error("service b must trust its own CA")
	}
	if reg.VerifyService("prod", "b", []*x509.Certificate{leafA}) {
		t.Error("service b must NOT trust service a's CA")
	}

	// The handshake union for the shared host offers BOTH CAs (so either
	// client is asked to present a cert); trust is still per service above.
	cfg := reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "shared.example.com"},
		&tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, nil }})
	if cfg == nil {
		t.Fatal("shared host should yield a handshake config")
	}
	okA, _ := verifyClientChain(cfg.ClientCAs, nil, []*x509.Certificate{leafA}, nil)
	okB, _ := verifyClientChain(cfg.ClientCAs, nil, []*x509.Certificate{leafB}, nil)
	if !okA || !okB {
		t.Error("union must accept both services' client certs as the handshake hint")
	}

	// Removing one service rebuilds the union to the other's CA only.
	reg.ForgetService("prod", "a")
	cfg = reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "shared.example.com"},
		&tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, nil }})
	if cfg == nil {
		t.Fatal("host still has service b")
	}
	if okA, _ := verifyClientChain(cfg.ClientCAs, nil, []*x509.Certificate{leafA}, nil); okA {
		t.Error("union must drop a's CA after a is forgotten")
	}
	if okB, _ := verifyClientChain(cfg.ClientCAs, nil, []*x509.Certificate{leafB}, nil); !okB {
		t.Error("union must still carry b's CA")
	}
}

func TestParseCACerts(t *testing.T) {
	if got := ParseCACerts([]byte("not a pem")); got != nil {
		t.Errorf("garbage PEM = %v, want nil", got)
	}
	ca := newTestCA(t, "ca")
	pemBytes := pemCert(ca.cert)
	certs := ParseCACerts(pemBytes)
	if len(certs) != 1 {
		t.Fatalf("got %d certs, want 1", len(certs))
	}
}

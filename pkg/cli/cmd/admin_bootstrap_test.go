package cmd

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// When admin bootstrap can't connect because it dialed a TLS server in
// plaintext (no trusted context), the error gains the context set/trust hint.
func TestBootstrapConnectErrorHintsWhenServerSpeaksTLS(t *testing.T) {
	ln := selfSignedTLSListener(t)
	viper.Reset()
	t.Cleanup(viper.Reset)
	writeCLIConfig(t, "current-context: dev\ncontexts:\n  dev:\n    server: "+ln.Addr().String()+"\n    tls: false\n")
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}

	orig := errors.New("context deadline exceeded")
	got := bootstrapConnectError(orig)
	if got == orig {
		t.Fatal("expected a trust hint to be added")
	}
	msg := got.Error()
	if !strings.Contains(msg, "serving TLS") || !strings.Contains(msg, "rune context trust dev") {
		t.Fatalf("hint should name the existing context: %q", msg)
	}
	if strings.Contains(msg, "context set") {
		t.Fatalf("an existing context should not be re-created: %q", msg)
	}
	if !errors.Is(got, orig) {
		t.Fatal("hint must wrap the original error")
	}
}

// With no context, the hint suggests creating and trusting one called "admin"
// (the name the docs use); with one already set it only trusts that one.
func TestBootstrapTrustHint(t *testing.T) {
	orig := errors.New("context deadline exceeded")

	none := bootstrapTrustHint("host:7863", "", orig).Error()
	if !strings.Contains(none, "rune context set admin --server host:7863 --token none") ||
		!strings.Contains(none, "rune context trust admin") {
		t.Fatalf("no-context hint should set up and trust \"admin\": %q", none)
	}

	existing := bootstrapTrustHint("host:7863", "prod", orig).Error()
	if !strings.Contains(existing, "rune context trust prod") {
		t.Fatalf("existing-context hint should trust it by name: %q", existing)
	}
	if strings.Contains(existing, "context set") {
		t.Fatalf("existing-context hint should not create a context: %q", existing)
	}
}

// A plaintext server (the dial simply failed) gets no TLS hint.
func TestBootstrapConnectErrorUnchangedForPlaintextServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			_ = c.Close()
		}
	}()
	viper.Reset()
	t.Cleanup(viper.Reset)
	writeCLIConfig(t, "current-context: dev\ncontexts:\n  dev:\n    server: "+ln.Addr().String()+"\n    tls: false\n")
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}

	orig := errors.New("context deadline exceeded")
	if got := bootstrapConnectError(orig); got != orig {
		t.Fatalf("a plaintext server should yield the original error, got %q", got.Error())
	}
}

// A context that already dials TLS keeps the original error — a cert/hostname
// failure is the login-style case, not this one.
func TestBootstrapConnectErrorUnchangedForTLSContext(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	writeCLIConfig(t, "current-context: dev\ncontexts:\n  dev:\n    server: host:7863\n    tls: true\n")
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}

	orig := errors.New("boom")
	if got := bootstrapConnectError(orig); got != orig {
		t.Fatalf("a TLS context must not get the plaintext hint, got %q", got.Error())
	}
}

package cmd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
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
	// The re-run command uses a bare placeholder, not <token> (a shell redirect).
	if !strings.Contains(err.Error(), "--token TOKEN") || strings.Contains(err.Error(), "<token>") {
		t.Errorf("verify-path hint should carry a shell-safe --token TOKEN placeholder: %v", err)
	}
}

// genCertDERKey makes a self-signed P-256 cert for the given IP/DNS names.
func genCertDERKey(t *testing.T, ips []net.IP, dns []string) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "rune-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  ips,
		DNSNames:     dns,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der, key
}

// tlsListenerFor serves der/key and drives each handshake so a client sees it.
func tlsListenerFor(t *testing.T, der []byte, key *ecdsa.PrivateKey) net.Listener {
	t.Helper()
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

// writePEMFile writes a cert PEM usable as a context caFile.
func writePEMFile(t *testing.T, der []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

// closingListener accepts a TCP connection and closes it at once — no TLS. A
// preflight handshake to it fails with a non-certificate error (EOF).
func closingListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
			_ = c.Close()
		}
	}()
	return ln
}

// A non-certificate preflight failure must not short-circuit the login: it
// falls through to the real gRPC dial, which owns reachability. The closing
// (non-TLS) listener makes the preflight fail fast with EOF; the gRPC dial then
// blocks for its whole budget. Guards the fall-through — make every preflight
// error fatal and this returns in milliseconds instead.
func TestLoginPreflightFallsThroughToGRPCDial(t *testing.T) {
	ln := closingListener(t)
	loginDialTimeout = 2 * time.Second
	t.Cleanup(func() { loginDialTimeout = 30 * time.Second })
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--server", "grpcs://" + ln.Addr().String(), "--token", "x"})

	start := time.Now()
	err := cmd.Execute()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected login to fail against a non-TLS listener")
	}
	if elapsed < 1200*time.Millisecond {
		t.Errorf("login returned in %s: the preflight short-circuited and the gRPC dial was not attempted", elapsed)
	}
	if strings.Contains(err.Error(), "context trust") {
		t.Errorf("a non-cert failure was dressed up as a trust problem: %v", err)
	}
}

// A hostname mismatch is caught by the preflight and reported fast, with "don't
// pin" advice. The context trusts the server's cert (via caFile) so the chain
// verifies, but dials it by a name the cert doesn't cover. Budget is left at
// the full 30s on purpose: the guard is the 10s bound — stop treating a
// mismatch as a fatal preflight result and the gRPC dial waits the whole 30s.
func TestLoginHostnameMismatchFastHint(t *testing.T) {
	der, key := genCertDERKey(t, []net.IP{net.ParseIP("127.0.0.1")}, nil) // IP-only, no DNS name
	ln := tlsListenerFor(t, der, key)
	caFile := writePEMFile(t, der)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	writeCLIConfig(t, fmt.Sprintf("contexts:\n  prod:\n    server: localhost:%s\n    tls: true\n    caFile: %s\n", port, caFile))
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--token", "x"})

	start := time.Now()
	execErr := cmd.Execute()
	elapsed := time.Since(start)

	if execErr == nil {
		t.Fatal("expected a hostname-mismatch failure dialing localhost against an IP-only cert")
	}
	if elapsed > 10*time.Second {
		t.Errorf("mismatch not caught fast (%s): loginDial no longer treats a mismatch as fatal?", elapsed)
	}
	if !strings.Contains(execErr.Error(), "different name") || strings.Contains(execErr.Error(), "context trust") {
		t.Errorf("not the hostname-mismatch hint: %v", execErr)
	}
}

// The --token-file branch of the hint wiring: the printed flag is --token-file
// with the path shell-quoted (not the default --token placeholder). Guards the
// branch and the shell-quoting together.
func TestLoginHintTokenFileBranch(t *testing.T) {
	ln := selfSignedTLSListener(t)
	tf := filepath.Join(t.TempDir(), "my token.txt") // a space forces quoting
	if err := os.WriteFile(tf, []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--server", "grpcs://" + ln.Addr().String(), "--token-file", tf})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected an untrusted-cert failure")
	}
	want := "--token-file " + shellSingleQuote(tf)
	if !strings.Contains(err.Error(), want) {
		t.Errorf("hint lacks the shell-quoted token-file flag %q: %v", want, err)
	}
	if strings.Contains(err.Error(), "--token TOKEN") {
		t.Errorf("hint shows the default token flag, not token-file: %v", err)
	}
}

// The --token-stdin branch: the hint echoes --token-stdin, not the default
// --token TOKEN. Guards the tokenStdin arm of the credFlags switch (changing
// `case tokenStdin:` to `case false:` would otherwise pass).
func TestLoginHintTokenStdinBranch(t *testing.T) {
	ln := selfSignedTLSListener(t)
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	in := strings.NewReader("piped-token\nrest")
	cmd.SetIn(in)
	cmd.SetArgs([]string{"prod", "--server", "grpcs://" + ln.Addr().String(), "--token-stdin"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected an untrusted-cert failure")
	}
	if !strings.Contains(err.Error(), "--token-stdin") {
		t.Errorf("hint lacks the --token-stdin flag: %v", err)
	}
	if strings.Contains(err.Error(), "--token TOKEN") {
		t.Errorf("hint shows the default token flag, not token-stdin: %v", err)
	}
	if in.Len() != len("rest") {
		t.Errorf("read past the token: %d bytes left", in.Len())
	}
}

// The --enroll branch: the hint sets+pins with a literal placeholder token and
// warns off pasting the real grant, and never offers --no-verify (the exchange
// can't be skipped). Guards the enrollOrRefresh wiring and the wording.
func TestLoginHintEnrollBranch(t *testing.T) {
	ln := selfSignedTLSListener(t)
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--server", "grpcs://" + ln.Addr().String(), "--enroll", "code123"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected an untrusted-cert failure")
	}
	msg := err.Error()
	if !strings.Contains(msg, "rune context set prod") || !strings.Contains(msg, "--token placeholder") {
		t.Errorf("enroll hint lacks the set+placeholder flow: %v", err)
	}
	if !strings.Contains(msg, "do not paste your real refresh grant") {
		t.Errorf("enroll hint lacks the grant warning: %v", err)
	}
	if strings.Contains(msg, "--no-verify") {
		t.Errorf("enroll hint wrongly offers --no-verify: %v", err)
	}
}

// The caFile branch: a context with a caFile that doesn't trust the server
// points at the CA/host, not at trust-on-first-use. Dialed by the cert's own IP
// so there's no hostname mismatch — only an unknown-authority failure. Guards
// the caFileSet wiring.
func TestLoginHintCAFileBranch(t *testing.T) {
	ln := selfSignedTLSListener(t) // serves its own self-signed cert for 127.0.0.1
	otherDER, _ := genCertDERKey(t, []net.IP{net.ParseIP("127.0.0.1")}, nil)
	caFile := writePEMFile(t, otherDER) // a different CA: does not sign the server
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	writeCLIConfig(t, fmt.Sprintf("contexts:\n  prod:\n    server: 127.0.0.1:%s\n    tls: true\n    caFile: %s\n", port, caFile))
	cmd := newLoginCmd()
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--token", "x"})

	execErr := cmd.Execute()
	if execErr == nil {
		t.Fatal("expected an untrusted-cert failure with a non-matching caFile")
	}
	if !strings.Contains(execErr.Error(), "caFile") || strings.Contains(execErr.Error(), "context trust") {
		t.Errorf("not the caFile hint: %v", execErr)
	}
}

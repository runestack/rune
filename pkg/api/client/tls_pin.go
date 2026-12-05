package client

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc/credentials"
)

// IsCertHostnameMismatch reports whether err is specifically a certificate
// name mismatch — the cert is otherwise valid (often signed by a CA the
// operator chose) but was issued for a different name than the host dialed,
// e.g. DNS points at the wrong server. This is NOT a trust problem, so it is
// kept separate from IsCertUntrusted: pinning past it (SPKI in place of chain
// and hostname checks) would hide a real misconnection.
func IsCertHostnameMismatch(err error) bool {
	if err == nil {
		return false
	}
	var host x509.HostnameError
	if errors.As(err, &host) {
		return true
	}
	// gRPC may flatten the HostnameError to a string; match the stable cores of
	// its three forms (named SANs, no IP SAN, no names at all).
	msg := err.Error()
	return strings.Contains(msg, "x509: certificate is valid for") ||
		strings.Contains(msg, "doesn't contain any IP SANs") ||
		strings.Contains(msg, "not valid for any names")
}

// IsCertUntrusted reports whether err is a TLS certificate verification
// failure that trust-on-first-use can resolve — an untrusted or self-signed
// cert, an unknown authority, or an expired cert — as opposed to a transport,
// auth, or wrong-pin error, or a pure hostname mismatch (see
// IsCertHostnameMismatch). A pinned dial reports a mismatch with its own clear
// message, which this does not match. gRPC often flattens the handshake error
// to a string, so after unwrapping to the x509/tls types this falls back to
// the stable core of that message.
func IsCertUntrusted(err error) bool {
	if err == nil || IsCertHostnameMismatch(err) {
		return false
	}
	var (
		cve     *tls.CertificateVerificationError
		ua      x509.UnknownAuthorityError
		invalid x509.CertificateInvalidError
	)
	if errors.As(err, &cve) || errors.As(err, &ua) || errors.As(err, &invalid) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "x509:") ||
		strings.Contains(msg, "tls: failed to verify certificate") ||
		strings.Contains(msg, "certificate signed by unknown authority")
}

// pinnedTransportCreds verifies the server by the SPKI fingerprint pin alone,
// skipping hostname and chain verification. The server certificate is
// self-signed and usually IP-addressed, so a CA chain and a hostname do not
// apply; the pin — SHA-256 of the leaf's SubjectPublicKeyInfo, which survives
// a certificate re-issue under the same key — is the trust anchor. pin is
// "sha256:<hex>", as runed logs it and `rune context trust` records it.
func pinnedTransportCreds(pin string) (credentials.TransportCredentials, error) {
	want, err := parsePin(pin)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(&tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // verified by the SPKI pin below
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("tls pin: server presented no certificate")
			}
			leaf, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("tls pin: parse server certificate: %w", err)
			}
			if !spkiMatches(leaf, want) {
				return errors.New("tls pin: server certificate fingerprint does not match the pinned value")
			}
			return nil
		},
	}), nil
}

// PreflightServerCert completes a TLS handshake to address with a short
// deadline, returning the certificate verification error (if any) at once.
// gRPC retries a failed handshake as if it were temporary and only gives up at
// its dial deadline, reporting a bare "context deadline exceeded"; running this
// first lets an interactive command surface an untrusted self-signed cert in a
// second with the real cause. caFile, when set, is the trust root; otherwise
// the system roots apply. It is only meaningful for the no-pin path — a pinned
// dial verifies by SPKI, not chain — so callers skip it when a pin is set.
func PreflightServerCert(address, caFile string, timeout time.Duration) error {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return fmt.Errorf("read CA file %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("no certificates found in CA file %s", caFile)
		}
		cfg.RootCAs = pool
	}
	host := strings.TrimPrefix(strings.TrimPrefix(address, "grpcs://"), "grpc://")
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: timeout}, "tcp", host, cfg)
	if err != nil {
		return err
	}
	return conn.Close()
}

// parsePin decodes a "sha256:<hex>" pin into its 32 raw bytes.
func parsePin(pin string) ([]byte, error) {
	const prefix = "sha256:"
	if len(pin) <= len(prefix) || pin[:len(prefix)] != prefix {
		return nil, fmt.Errorf("tls pin %q must be %q followed by hex", pin, prefix)
	}
	b, err := hex.DecodeString(pin[len(prefix):])
	if err != nil {
		return nil, fmt.Errorf("tls pin %q: %w", pin, err)
	}
	if len(b) != sha256.Size {
		return nil, fmt.Errorf("tls pin %q: want %d bytes, got %d", pin, sha256.Size, len(b))
	}
	return b, nil
}

func spkiMatches(cert *x509.Certificate, want []byte) bool {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return string(sum[:]) == string(want)
}

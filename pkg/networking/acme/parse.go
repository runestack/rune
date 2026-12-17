// Package acme: helpers that touch crypto/x509 + encoding/pem.
// Kept in a separate file so acme.go stays focused on the state
// machine.
package acme

import (
	"crypto/x509"
	"encoding/pem"
	"time"
)

// parseFirstCertNotAfter returns the NotAfter of the first certificate in p.
func parseFirstCertNotAfter(p []byte) (time.Time, error) {
	c, err := parseFirstCert(p)
	if err != nil {
		return time.Time{}, err
	}
	return c.NotAfter, nil
}

// parseFirstCert walks the PEM blocks in p and parses the first CERTIFICATE
// block. Any other block types are skipped. Returns errNoCert if no
// certificate is found.
func parseFirstCert(p []byte) (*x509.Certificate, error) {
	rest := p
	for {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			return nil, errNoCert
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		return x509.ParseCertificate(blk.Bytes)
	}
}

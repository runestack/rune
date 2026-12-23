package ingress

import (
	"crypto"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"testing"
	"time"
)

// maxConstraintComparisons bounds how many name-constraint comparisons x509 will
// run, and that bound changes the outcome for an otherwise-valid chain: the count
// is roughly (#SANs on the leaf) x (#permitted domains on the CA), so a leaf with
// ~26 SANs under a CA permitting ~100 domains exceeds 2500 and Rune refuses it,
// though x509 with a higher cap accepts the same chain. This pins that behaviour
// (and the bound) — raising or removing the cap makes the big case pass.
func TestVerifyClientChain_NameConstraintComparisonLimit(t *testing.T) {
	// permitted builds n permitted-DNS-domain constraints where only the last is
	// "match.example.com"; leaf SANs fall under that one, so x509 compares each SAN
	// against all n constraints before finding its match — maximizing the count.
	permitted := func(n int) []string {
		d := make([]string, 0, n)
		for i := 0; i < n-1; i++ {
			d = append(d, fmt.Sprintf("z%d.example.com", i))
		}
		return append(d, "match.example.com")
	}
	sans := func(n int) []string {
		s := make([]string, 0, n)
		for i := 0; i < n; i++ {
			s = append(s, fmt.Sprintf("a%d.match.example.com", i))
		}
		return s
	}
	mkCA := func(permittedDomains []string) (*x509.Certificate, crypto.Signer) {
		key := p256k()
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "nc-ca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
			PermittedDNSDomains:   permittedDomains,
		}
		return mkCert(t, tmpl, tmpl, key.Public(), key), key
	}
	mkLeaf := func(ca *x509.Certificate, caKey crypto.Signer, dnsNames []string) *x509.Certificate {
		key := p256k()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: "client"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			DNSNames:     dnsNames,
		}
		return mkCert(t, tmpl, ca, key.Public(), caKey)
	}

	// Big: 26 SANs x 100 permitted domains = 2600 > 2500. Rune refuses.
	caBig, keyBig := mkCA(permitted(100))
	leafBig := mkLeaf(caBig, keyBig, sans(26))
	poolBig := poolFrom([]*x509.Certificate{caBig})
	if ok, _ := verifyClientChain(poolBig, []*x509.Certificate{caBig}, []*x509.Certificate{leafBig}, newSigBudget()); ok {
		t.Fatal("26 SANs under 100 permitted domains exceeds the comparison cap; Rune must refuse")
	}
	// The same chain is valid to x509 given a generous comparison budget, so the
	// refusal above is the cap doing its job, not an invalid certificate.
	if _, err := leafBig.Verify(x509.VerifyOptions{
		Roots:                     poolBig,
		KeyUsages:                 []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		MaxConstraintComparisions: 1 << 20,
	}); err != nil {
		t.Fatalf("x509 with a high comparison cap should accept the chain: %v", err)
	}

	// Small: 2 SANs x 2 permitted domains = 4 < 2500. Rune accepts.
	caSmall, keySmall := mkCA(permitted(2))
	leafSmall := mkLeaf(caSmall, keySmall, sans(2))
	poolSmall := poolFrom([]*x509.Certificate{caSmall})
	if ok, _ := verifyClientChain(poolSmall, []*x509.Certificate{caSmall}, []*x509.Certificate{leafSmall}, newSigBudget()); !ok {
		t.Fatal("a chain well under the comparison cap must be accepted")
	}
}

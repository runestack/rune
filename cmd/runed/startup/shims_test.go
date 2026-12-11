package startup

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	acmesvc "github.com/runestack/rune/pkg/networking/acme"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// flakyCertStore fails Get while getErr is set.
type flakyCertStore struct {
	acmesvc.CertStore
	getErr error
}

func (s *flakyCertStore) Get(ctx context.Context, host string) ([]byte, []byte, error) {
	if s.getErr != nil {
		return nil, nil, s.getErr
	}
	return s.CertStore.Get(ctx, host)
}

func selfSigned(t *testing.T, host string, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// A renewal whose write lands but whose reload fails must not leave the old
// cert cached: the orchestrator's retry may find the new one in the store
// and keep it without writing again, so the cache would serve the old cert
// until it expired.
func TestCertStoreWithReload_AFailedReloadDropsTheCachedCert(t *testing.T) {
	ctx := context.Background()
	const host = "api.example.com"
	certs := &flakyCertStore{CertStore: acmesvc.NewMemCertStore()}
	loader := ingress.NewCertLoader(certs)
	w := acmeCertStoreWithReload{store: certs, loader: loader}
	hello := &tls.ClientHelloInfo{ServerName: host}

	oldCert, oldKey := selfSigned(t, host, 1)
	require.NoError(t, w.Set(ctx, host, oldCert, oldKey))
	served, err := loader.GetCertificate(hello)
	require.NoError(t, err)
	oldLeaf := served.Certificate[0]

	certs.getErr = errors.New("file with ID: 3 not found")
	newCert, newKey := selfSigned(t, host, 2)
	require.Error(t, w.Set(ctx, host, newCert, newKey))

	certs.getErr = nil
	served, err = loader.GetCertificate(hello)
	require.NoError(t, err)
	assert.NotEqual(t, oldLeaf, served.Certificate[0], "still serving the old cert")
}

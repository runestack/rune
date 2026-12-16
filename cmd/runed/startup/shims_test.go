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
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	acmesvc "github.com/runestack/rune/pkg/networking/acme"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/types"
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
	return selfSignedFor(t, host, serial, 90*24*time.Hour)
}

func selfSignedFor(t *testing.T, host string, serial int64, validity time.Duration) (certPEM, keyPEM []byte) {
	t.Helper()
	return selfSignedBetween(t, host, serial, time.Now().Add(-time.Hour), time.Now().Add(validity))
}

func selfSignedBetween(t *testing.T, host string, serial int64, from, until time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    from,
		NotAfter:     until,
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

// countingIssuer returns the same cert on every Issue and counts calls.
type countingIssuer struct {
	cert, key []byte
	calls     atomic.Int32
}

func (i *countingIssuer) Issue(context.Context, string) ([]byte, []byte, error) {
	i.calls.Add(1)
	return i.cert, i.key, nil
}

type nopStatus struct{}

func (nopStatus) UpdateIngressCert(context.Context, string, string, types.IngressCertStatus) error {
	return nil
}

// A renewal that returns a cert the parser rejects must leave the old cert
// stored and served, and must not be retried, not even by a restart.
func TestCertStoreWithReload_AGarbageRenewalKeepsTheOldCertServed(t *testing.T) {
	ctx := context.Background()
	const host = "api.example.com"
	store := acmesvc.NewMemCertStore()
	loader := ingress.NewCertLoader(store)
	w := acmeCertStoreWithReload{store: store, loader: loader}
	hello := &tls.ClientHelloInfo{ServerName: host}

	oldCert, oldKey := selfSigned(t, host, 1) // 90 days: inside a 100-day renewal window
	require.NoError(t, w.Set(ctx, host, oldCert, oldKey))
	served, err := loader.GetCertificate(hello)
	require.NoError(t, err)
	oldLeaf := served.Certificate[0]

	_, garbageKey := selfSigned(t, host, 2)
	iss := &countingIssuer{
		cert: []byte("-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydA==\n-----END CERTIFICATE-----\n"),
		key:  garbageKey,
	}
	for restart := 0; restart < 3; restart++ {
		o := acmesvc.New(acmesvc.Config{
			Issuer: iss, Certs: w, Status: nopStatus{},
			Logger:      log.GetDefaultLogger(),
			RenewBefore: 100 * 24 * time.Hour,
			Retry:       acmesvc.RetryPolicy{Initial: 5 * time.Millisecond, Max: 20 * time.Millisecond, Multiplier: 2},
		})
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = o.Run(runCtx); close(done) }()
		o.Submit(acmesvc.Request{Namespace: "prod", Name: "api", Host: host})
		time.Sleep(200 * time.Millisecond) // many retries
		cancel()
		<-done
	}
	assert.EqualValues(t, 1, iss.calls.Load(), "a refused renewal was issued again")

	stored, _, err := store.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, oldCert, stored, "the refused cert replaced the stored one")
	served, err = loader.GetCertificate(hello)
	require.NoError(t, err)
	assert.Equal(t, oldLeaf, served.Certificate[0], "no longer serving the old cert")
}

// A cert the orchestrator finds in the store and keeps is served, even when
// something else wrote it and the loader still caches the one before.
func TestACMEConfig_AReusedCertIsServed(t *testing.T) {
	ctx := context.Background()
	const host = "api.example.com"
	store := acmesvc.NewMemCertStore()
	loader := ingress.NewCertLoader(store)
	w := acmeCertStoreWithReload{store: store, loader: loader}
	oldCert, oldKey := selfSigned(t, host, 1)
	require.NoError(t, w.Set(ctx, host, oldCert, oldKey))
	newCert, newKey := selfSigned(t, host, 2)
	require.NoError(t, store.Set(ctx, host, newCert, newKey)) // past the wrapper

	cfg := acmeConfig(w)
	cfg.Issuer, cfg.Status = &countingIssuer{}, nopStatus{}
	acmesvc.New(cfg).Submit(acmesvc.Request{Namespace: "prod", Name: "api", Host: host})

	want, err := tls.X509KeyPair(newCert, newKey)
	require.NoError(t, err)
	got, err := loader.GetCertificate(&tls.ClientHelloInfo{ServerName: host})
	require.NoError(t, err)
	assert.Equal(t, want.Certificate[0], got.Certificate[0], "still serving the cached cert")
}

// If the reused cert cannot be read back, the cached one is dropped rather
// than served past its expiry.
func TestACMEConfig_AFailedReloadOnReuseDropsTheCachedCert(t *testing.T) {
	ctx := context.Background()
	const host = "api.example.com"
	store := &flakyCertStore{CertStore: acmesvc.NewMemCertStore()}
	loader := ingress.NewCertLoader(store)
	w := acmeCertStoreWithReload{store: store, loader: loader}
	oldCert, oldKey := selfSigned(t, host, 1)
	require.NoError(t, w.Set(ctx, host, oldCert, oldKey))
	newCert, newKey := selfSigned(t, host, 2)
	require.NoError(t, store.Set(ctx, host, newCert, newKey))

	store.getErr = errors.New("disk error")
	acmeConfig(w).Reused(ctx, host)
	store.getErr = nil

	want, err := tls.X509KeyPair(newCert, newKey)
	require.NoError(t, err)
	got, err := loader.GetCertificate(&tls.ClientHelloInfo{ServerName: host})
	require.NoError(t, err)
	assert.Equal(t, want.Certificate[0], got.Certificate[0])
}

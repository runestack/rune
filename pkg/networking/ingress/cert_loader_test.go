package ingress

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/runestack/rune/pkg/networking/acme"
)

// An empty stored record reads as no cert: Reload succeeds and drops the
// cached cert, as it does when the record is gone.
func TestCertLoader_AnEmptyRecordDropsTheCachedCert(t *testing.T) {
	ctx := context.Background()
	const host = "api.example.com"
	store := acme.NewMemCertStore()
	cert, key := generateSelfSignedCert(t, host)
	if err := store.Set(ctx, host, cert, key); err != nil {
		t.Fatal(err)
	}
	l := NewCertLoader(store)
	if err := l.Reload(ctx, host); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, host, cert, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.Reload(ctx, host); err != nil {
		t.Fatalf("Reload of an empty record: %v", err)
	}
	if got, _ := l.GetCertificate(&tls.ClientHelloInfo{ServerName: host}); got != nil {
		t.Fatal("still serving the cached cert after the record was emptied")
	}
}

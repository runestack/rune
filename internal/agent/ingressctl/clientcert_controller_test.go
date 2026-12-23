package ingressctl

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

	"github.com/runestack/rune/internal/agent/dataplane"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// ca is a CA certificate (PEM) plus a client leaf it signed.
type ca struct {
	pem  string
	leaf *x509.Certificate
}

func makeCA(t *testing.T) ca {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, &caTmpl, &caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano() + 1),
		Subject:      pkix.Name{CommonName: "client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, &leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	return ca{pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})), leaf: leaf}
}

func caController(t *testing.T) (*Controller, *repos.SecretRepo, *ingress.ClientCARegistry) {
	t.Helper()
	st := store.NewTestStore()
	repo := repos.NewSecretRepo(st,
		repos.WithKEKBytes(make([]byte, 32)),
		repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	reg := ingress.NewClientCARegistry()
	return New(Config{Secrets: repo, ClientCAs: reg}), repo, reg
}

func putSecret(t *testing.T, repo *repos.SecretRepo, ns, name, caPEM string) {
	t.Helper()
	s := &types.Secret{Namespace: ns, Name: name, Type: "static", Data: map[string]string{"ca.crt": caPEM}}
	if _, err := repo.Get(context.Background(), ns, name); err == nil {
		if err := repo.Update(context.Background(), ns, name, s); err != nil {
			t.Fatalf("update secret: %v", err)
		}
		return
	}
	if err := repo.Create(context.Background(), s); err != nil {
		t.Fatalf("create secret: %v", err)
	}
}

func svcWithCA(ns, name, host, caSecret string) *types.Service {
	return &types.Service{
		Namespace: ns,
		Name:      name,
		Expose:    &types.ServiceExpose{Host: host, ClientCert: &types.ExposeClientCert{CASecret: caSecret}},
	}
}

func trusts(reg *ingress.ClientCARegistry, ns, name string, leaf *x509.Certificate) bool {
	return reg.VerifyService(ns, name, []*x509.Certificate{leaf})
}

// A service's CA loads and authorizes only its own clients.
func TestClientCert_LoadsPerService(t *testing.T) {
	c, repo, reg := caController(t)
	a := makeCA(t)
	other := makeCA(t)
	putSecret(t, repo, "prod", "ca", a.pem)

	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "app.example.com", "ca"))

	if !reg.HasServicePool("prod", "api") {
		t.Fatal("pool not installed")
	}
	if !trusts(reg, "prod", "api", a.leaf) {
		t.Error("own CA's client should be trusted")
	}
	if trusts(reg, "prod", "api", other.leaf) {
		t.Error("an unrelated CA's client must not be trusted")
	}
}

// A secret deleted and recreated with different content lands at version 1
// again (releasectl Revert -> Create). Reload keyed on content, not version,
// must pick up the new CA even though the version did not advance.
func TestClientCert_DeleteRecreateSameVersionReloads(t *testing.T) {
	c, repo, reg := caController(t)
	a := makeCA(t)
	b := makeCA(t)
	svc := svcWithCA("prod", "api", "app.example.com", "ca")

	putSecret(t, repo, "prod", "ca", a.pem)
	c.applyClientCert(context.Background(), svc)
	if v1, _ := repo.Get(context.Background(), "prod", "ca"); v1.Version != 1 {
		t.Fatalf("precondition: first version = %d, want 1", v1.Version)
	}
	if !trusts(reg, "prod", "api", a.leaf) {
		t.Fatal("CA A not trusted after first load")
	}

	// Delete + recreate with B: version resets to 1.
	if err := repo.Delete(context.Background(), "prod", "ca"); err != nil {
		t.Fatal(err)
	}
	putSecret(t, repo, "prod", "ca", b.pem)
	if v, _ := repo.Get(context.Background(), "prod", "ca"); v.Version != 1 {
		t.Fatalf("recreated version = %d, want 1 (the case version keying would miss)", v.Version)
	}

	c.applyClientCert(context.Background(), svc)
	if trusts(reg, "prod", "api", a.leaf) {
		t.Error("stale CA A still trusted after delete+recreate")
	}
	if !trusts(reg, "prod", "api", b.leaf) {
		t.Error("new CA B not trusted after delete+recreate")
	}
}

// A deleted CA secret withdraws the service's pool (fail closed), not keeps it.
func TestClientCert_DeletedSecretWithdraws(t *testing.T) {
	c, repo, reg := caController(t)
	a := makeCA(t)
	svc := svcWithCA("prod", "api", "app.example.com", "ca")
	putSecret(t, repo, "prod", "ca", a.pem)
	c.applyClientCert(context.Background(), svc)
	if !reg.HasServicePool("prod", "api") {
		t.Fatal("precondition: pool should be installed")
	}

	if err := repo.Delete(context.Background(), "prod", "ca"); err != nil {
		t.Fatal(err)
	}
	c.applyClientCert(context.Background(), svc)
	if reg.HasServicePool("prod", "api") {
		t.Error("pool must be withdrawn after the CA secret is deleted")
	}
}

// A secret present but with no usable ca.crt withdraws the pool.
func TestClientCert_UnusableCAWithdraws(t *testing.T) {
	for _, tc := range []struct{ name, caPEM string }{
		{"empty", ""},
		{"garbage", "not a certificate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo, reg := caController(t)
			a := makeCA(t)
			svc := svcWithCA("prod", "api", "app.example.com", "ca")
			putSecret(t, repo, "prod", "ca", a.pem)
			c.applyClientCert(context.Background(), svc)
			if !reg.HasServicePool("prod", "api") {
				t.Fatal("precondition: pool installed")
			}
			putSecret(t, repo, "prod", "ca", tc.caPEM)
			c.applyClientCert(context.Background(), svc)
			if reg.HasServicePool("prod", "api") {
				t.Errorf("pool must be withdrawn when ca.crt is %s", tc.name)
			}
		})
	}
}

// An unparseable caSecret ref withdraws the pool rather than leaving the
// previous CA trusted.
func TestClientCert_BadRefWithdraws(t *testing.T) {
	c, repo, reg := caController(t)
	a := makeCA(t)
	putSecret(t, repo, "prod", "ca", a.pem)
	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "app.example.com", "ca"))
	if !reg.HasServicePool("prod", "api") {
		t.Fatal("precondition: pool installed")
	}
	// "a/b/c" has more than one '/' and no scheme, so the ref does not parse.
	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "app.example.com", "a/b/c"))
	if reg.HasServicePool("prod", "api") {
		t.Error("pool must be withdrawn when the caSecret ref does not parse")
	}
}

// Removing clientCert (or the service) prunes the pool on the next pass.
func TestClientCert_PruneOnRemoval(t *testing.T) {
	c, repo, reg := caController(t)
	a := makeCA(t)
	putSecret(t, repo, "prod", "ca", a.pem)
	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "app.example.com", "ca"))
	if !reg.HasServicePool("prod", "api") {
		t.Fatal("precondition: pool installed")
	}
	c.pruneClientCAs(map[string]struct{}{}) // nothing declares clientCert now
	if reg.HasServicePool("prod", "api") {
		t.Error("pool must be pruned when no service declares clientCert")
	}
}

// mapGetter serves secrets by name and can be told to fail specific names, so a
// test can model a transient blip or a repointed-and-unreadable caSecret.
type mapGetter struct {
	secrets  map[string]*types.Secret
	errNames map[string]error
}

func (g mapGetter) Get(_ context.Context, _, name string) (*types.Secret, error) {
	if e, ok := g.errNames[name]; ok {
		return nil, e
	}
	if s, ok := g.secrets[name]; ok {
		return s, nil
	}
	return nil, store.ErrNotFound
}

// A store error that is not "not found", on the SAME caSecret ref that is
// already loaded, keeps the current pool: a transient store blip must not
// withdraw a service's CA and take a protected site down.
func TestClientCert_StoreErrorKeepsPool(t *testing.T) {
	a := makeCA(t)
	g := &mapGetter{
		secrets:  map[string]*types.Secret{"ca": {Namespace: "prod", Name: "ca", Data: map[string]string{"ca.crt": a.pem}}},
		errNames: map[string]error{},
	}
	reg := ingress.NewClientCARegistry()
	c := New(Config{Secrets: g, ClientCAs: reg})
	svc := svcWithCA("prod", "api", "app.example.com", "ca")

	c.applyClientCert(context.Background(), svc) // loads the pool, records the ref
	if !reg.HasServicePool("prod", "api") {
		t.Fatal("precondition: pool installed")
	}

	g.errNames["ca"] = errors.New("store unavailable") // same ref now blips
	c.applyClientCert(context.Background(), svc)

	if !reg.HasServicePool("prod", "api") {
		t.Fatal("pool withdrawn on a transient (non-not-found) store error")
	}
	if !trusts(reg, "prod", "api", a.leaf) {
		t.Error("existing CA no longer trusted after a transient store error")
	}
}

// If caSecret is repointed to a different secret that can't be read, the old CA
// must NOT keep being trusted: the pool is withdrawn (fail closed) rather than
// trusting a CA the service no longer points at.
func TestClientCert_RepointUnreadableWithdraws(t *testing.T) {
	a := makeCA(t)
	g := &mapGetter{
		secrets:  map[string]*types.Secret{"ca": {Namespace: "prod", Name: "ca", Data: map[string]string{"ca.crt": a.pem}}},
		errNames: map[string]error{"ca2": errors.New("store unavailable")},
	}
	reg := ingress.NewClientCARegistry()
	c := New(Config{Secrets: g, ClientCAs: reg})

	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "app.example.com", "ca"))
	if !reg.HasServicePool("prod", "api") {
		t.Fatal("precondition: pool installed from caSecret ca")
	}

	// Repoint to ca2, which is unreadable.
	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "app.example.com", "ca2"))
	if reg.HasServicePool("prod", "api") {
		t.Fatal("pool kept after caSecret repointed to an unreadable secret")
	}
}

// A mixed-case Host is normalized, so the handshake config is found by the
// lowercase SNI.
func TestClientCert_HostNormalized(t *testing.T) {
	c, repo, reg := caController(t)
	a := makeCA(t)
	putSecret(t, repo, "prod", "ca", a.pem)
	c.applyClientCert(context.Background(), svcWithCA("prod", "api", "App.Example.COM", "ca"))
	base := &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, nil }}
	if cfg := reg.ConfigFor(&tls.ClientHelloInfo{ServerName: "app.example.com"}, base); cfg == nil {
		t.Error("handshake config not found for the normalized host")
	}
}

// reconcileController builds a controller wired to a real store, router and
// secret repo, so a test can seed services and drive reconcile end to end.
func reconcileController(t *testing.T) (*Controller, *store.TestStore, *ingress.Router, *repos.SecretRepo, *ingress.ClientCARegistry) {
	t.Helper()
	st := store.NewTestStore()
	repo := repos.NewSecretRepo(st,
		repos.WithKEKBytes(make([]byte, 32)),
		repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	router := ingress.NewRouter()
	reg := ingress.NewClientCARegistry()
	c := New(Config{Store: st, Router: router, Secrets: repo, ClientCAs: reg, Cache: dataplane.NewCache()})
	return c, st, router, repo, reg
}

func exposedService(ns, name, host string, port int, expose types.ServiceExpose) types.Service {
	expose.Host = host
	return types.Service{
		ID:        ns + "-" + name,
		Namespace: ns,
		Name:      name,
		Ports:     []types.ServicePort{{Port: port}},
		Expose:    &expose,
	}
}

// reconcile stamps RequireClientCert and DenyAll onto the route table, so the
// gate (which keys off them) actually fires. Fails if either field stops being
// stamped.
func TestReconcile_StampsClientCertAndDenyAll(t *testing.T) {
	c, st, router, repo, _ := reconcileController(t)
	a := makeCA(t)
	putSecret(t, repo, "prod", "ca", a.pem)

	seedService(t, st, exposedService("prod", "api", "secure.example.com", 8080,
		types.ServiceExpose{ClientCert: &types.ExposeClientCert{CASecret: "ca"}}))
	seedService(t, st, exposedService("prod", "web", "locked.example.com", 8080,
		types.ServiceExpose{AllowCIDRs: []string{"not-a-cidr"}}))
	seedService(t, st, exposedService("prod", "open", "open.example.com", 8080,
		types.ServiceExpose{}))

	c.reconcile(context.Background())

	if rt, ok := router.Match("secure.example.com", "/"); !ok || !rt.RequireClientCert {
		t.Errorf("clientCert service route RequireClientCert=%v ok=%v, want true", rt.RequireClientCert, ok)
	}
	if rt, ok := router.Match("locked.example.com", "/"); !ok || !rt.DenyAll {
		t.Errorf("all-invalid allowCidrs route DenyAll=%v ok=%v, want true", rt.DenyAll, ok)
	}
	if rt, ok := router.Match("open.example.com", "/"); !ok || rt.RequireClientCert || rt.DenyAll {
		t.Errorf("plain route got RequireClientCert=%v DenyAll=%v, want both false", rt.RequireClientCert, rt.DenyAll)
	}
}

// Moving a clientCert service to a new host (same CA) must move its pool: the
// old host stops requesting a cert and the new one starts. Guards the
// content-hash short-circuit against skipping a host-only change.
func TestReconcile_ClientCertHostMove(t *testing.T) {
	c, st, _, repo, reg := reconcileController(t)
	a := makeCA(t)
	putSecret(t, repo, "prod", "ca", a.pem)
	base := &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, nil }}
	hostAsks := func(host string) bool {
		return reg.ConfigFor(&tls.ClientHelloInfo{ServerName: host}, base) != nil
	}

	seedService(t, st, exposedService("prod", "api", "old.example.com", 8080,
		types.ServiceExpose{ClientCert: &types.ExposeClientCert{CASecret: "ca"}}))
	c.reconcile(context.Background())
	if !hostAsks("old.example.com") {
		t.Fatal("precondition: old host should request a client cert")
	}

	// Move to a new host, same CA content.
	moved := exposedService("prod", "api", "new.example.com", 8080,
		types.ServiceExpose{ClientCert: &types.ExposeClientCert{CASecret: "ca"}})
	require.NoError(t, st.Update(context.Background(), types.ResourceTypeService, "prod", "api", &moved))
	c.reconcile(context.Background())

	if hostAsks("old.example.com") {
		t.Error("old host still requests a client cert after the move")
	}
	if !hostAsks("new.example.com") {
		t.Error("new host does not request a client cert after the move")
	}
}

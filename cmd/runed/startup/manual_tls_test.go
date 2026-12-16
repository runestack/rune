package startup

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/internal/agent/ingressctl"
	"github.com/runestack/rune/pkg/log"
	acmesvc "github.com/runestack/rune/pkg/networking/acme"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const manualHost = "api.example.com"

// passCountingStore counts service lists: the ingress controller makes one
// at the start of each reconcile pass.
type passCountingStore struct {
	store.Store
	passes atomic.Int64
}

func (s *passCountingStore) ListAll(ctx context.Context, rt types.ResourceType, out interface{}) error {
	if rt == types.ResourceTypeService {
		s.passes.Add(1)
	}
	return s.Store.ListAll(ctx, rt, out)
}

// writeCountingCerts counts writes to the persistent cert store, and fails
// them while failing is set. Each write takes delay.
type writeCountingCerts struct {
	acmesvc.CertStore
	writes  atomic.Int64
	failing atomic.Bool
	delay   time.Duration
}

func (s *writeCountingCerts) Set(ctx context.Context, host string, cert, key []byte) error {
	s.writes.Add(1)
	time.Sleep(s.delay)
	if s.failing.Load() {
		return errors.New("disk full")
	}
	return s.CertStore.Set(ctx, host, cert, key)
}

// warnLog collects log lines.
type warnLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *warnLog) Write(_ *log.Entry, b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, string(b))
	return nil
}
func (l *warnLog) Close() error { return nil }

func (l *warnLog) matching(sub string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		if strings.Contains(line, sub) {
			out = append(out, line)
		}
	}
	return out
}

// manualTLS runs the ingress controller over a Badger store, with the cert
// store wrapper and loader runed wires.
type manualTLS struct {
	t       *testing.T
	st      *passCountingStore
	secrets *repos.SecretRepo
	certs   *writeCountingCerts
	loader  *ingress.CertLoader
	logs    *warnLog
}

func newManualTLS(t *testing.T, iss acmesvc.Issuer, svcs ...*types.Service) *manualTLS {
	t.Helper()
	h := openManualTLS(t, svcs...)
	h.start(iss)
	return h
}

// openManualTLS opens the store and creates svcs, without reconciling.
func openManualTLS(t *testing.T, svcs ...*types.Service) *manualTLS {
	t.Helper()
	bs := store.NewBadgerStore(log.NewLogger())
	require.NoError(t, bs.Open(t.TempDir()))
	t.Cleanup(func() { _ = bs.Close() })
	kek := repos.WithKEKBytes(make([]byte, 32))
	limits := repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256})
	h := &manualTLS{
		t:       t,
		st:      &passCountingStore{Store: bs},
		secrets: repos.NewSecretRepo(bs, kek, limits),
		certs:   &writeCountingCerts{CertStore: acmesvc.NewBadgerCertStore(bs, kek, limits)},
		logs:    &warnLog{},
	}
	h.loader = ingress.NewCertLoader(h.certs)
	for _, svc := range svcs {
		require.NoError(t, bs.Create(context.Background(), types.ResourceTypeService, svc.Namespace, svc.Name, svc))
	}
	return h
}

// start runs the controller, and an ACME orchestrator when iss is set.
func (h *manualTLS) start(iss acmesvc.Issuer) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	shim := acmeCertStoreWithReload{store: h.certs, loader: h.loader}
	logger := log.NewLogger(log.WithOutput(h.logs))
	var wg sync.WaitGroup
	cfg := ingressctl.Config{
		Router: ingress.NewRouter(), Store: h.st, Secrets: h.secrets, Certs: shim,
		Logger: logger, ReconcilePeriod: 5 * time.Millisecond,
	}
	if iss != nil {
		orch := acmesvc.New(acmesvc.Config{Issuer: iss, Certs: shim, Status: nopStatus{}, Logger: logger})
		cfg.ACME = orch
		wg.Add(1)
		go func() { defer wg.Done(); _ = orch.Run(ctx) }()
	}
	ictl := ingressctl.New(cfg)
	wg.Add(1)
	go func() { defer wg.Done(); ictl.Run(ctx) }()
	h.t.Cleanup(func() { cancel(); wg.Wait() })
}

// wait lets n whole reconcile passes run.
func (h *manualTLS) wait(n int64) {
	h.t.Helper()
	target := h.st.passes.Load() + n + 1 // the pass in progress may predate the caller's change
	require.Eventually(h.t, func() bool { return h.st.passes.Load() > target }, 10*time.Second, time.Millisecond)
}

func (h *manualTLS) put(name string, cert, key []byte) {
	h.t.Helper()
	ctx := context.Background()
	sec := &types.Secret{Name: name, Namespace: "prod", Type: "static",
		Data: map[string]string{"tls.crt": string(cert), "tls.key": string(key)}}
	if _, err := h.secrets.Get(ctx, "prod", name); err == nil {
		require.NoError(h.t, h.secrets.Update(ctx, "prod", name, sec))
		return
	}
	require.NoError(h.t, h.secrets.Create(ctx, sec))
}

func (h *manualTLS) drop(name string) {
	h.t.Helper()
	require.NoError(h.t, h.secrets.Delete(context.Background(), "prod", name))
}

// repoint makes service use secret, and waits for a pass to act on it.
func (h *manualTLS) repoint(service, secret string) {
	h.t.Helper()
	var svc types.Service
	require.NoError(h.t, h.st.UpdateFunc(context.Background(), types.ResourceTypeService, "prod", service, &svc, func() error {
		svc.Expose.TLS.Secret = secret
		return nil
	}))
	h.wait(1)
}

// served asserts that both the running loader and one started afresh over
// the same store serve cert.
func (h *manualTLS) served(cert []byte, msg string) {
	h.t.Helper()
	for name, l := range map[string]*ingress.CertLoader{
		"running loader": h.loader, "restarted loader": ingress.NewCertLoader(h.certs),
	} {
		got, err := l.GetCertificate(&tls.ClientHelloInfo{ServerName: manualHost})
		if assert.NoError(h.t, err, "%s: %s", name, msg) {
			assert.Equal(h.t, certDER(h.t, cert), got.Certificate[0], "%s: %s", name, msg)
		}
	}
}

func certDER(t *testing.T, certPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	return block.Bytes
}

func exposed(name, path string, tlsCfg *types.ExposeServiceTLS) *types.Service {
	return &types.Service{
		ID: name, Name: name, Namespace: "prod",
		Ports:  []types.ServicePort{{Name: "http", Port: 80}},
		Expose: &types.ServiceExpose{Port: "http", Host: manualHost, Path: path, TLS: tlsCfg},
	}
}

func manualMode(secret string) *types.ExposeServiceTLS {
	return &types.ExposeServiceTLS{Mode: types.ExposeTLSModeManual, Secret: secret}
}

// Rotating a manual TLS secret to a pair that does not load keeps the old
// cert stored and served, writes nothing however long it stays bad, and
// recovers once the secret is corrected.
func TestManualTLS_ABadRotationKeepsTheOldCert(t *testing.T) {
	good, goodKey := selfSigned(t, manualHost, 1)
	fixed, fixedKey := selfSigned(t, manualHost, 2)
	for name, bad := range map[string][2][]byte{
		"mismatched key":   {fixed, goodKey},
		"unparseable cert": {[]byte("not a cert"), goodKey},
	} {
		t.Run(name, func(t *testing.T) {
			h := newManualTLS(t, nil, exposed("api", "", manualMode("api-tls")))
			h.put("api-tls", good, goodKey)
			h.wait(1)
			h.served(good, "before the rotation")
			writes := h.certs.writes.Load()

			h.put("api-tls", bad[0], bad[1])
			h.wait(10)
			h.served(good, "after a bad rotation")
			assert.Equal(t, writes, h.certs.writes.Load(), "wrote a pair that does not load")
			warned := h.logs.matching("do not load as a pair")
			if assert.Len(t, warned, 1, "want one warning over many passes") {
				assert.Contains(t, warned[0], "prod/api-tls")
			}

			h.put("api-tls", fixed, bad[1])
			h.wait(3)
			h.served(good, "after a second bad rotation")
			assert.Len(t, h.logs.matching("do not load as a pair"), 2, "a second bad rotation was not reported")

			h.put("api-tls", fixed, fixedKey)
			h.wait(1)
			h.served(fixed, "after the secret was corrected")
			h.wait(5)
			assert.Equal(t, writes+1, h.certs.writes.Load(), "want one write for the corrected pair")
		})
	}
}

// A secret deleted and created again starts over at version 1, so it can
// carry a version already handled.
func TestManualTLS_ARecreatedSecretIsPickedUp(t *testing.T) {
	good, goodKey := selfSigned(t, manualHost, 1)
	fixed, fixedKey := selfSigned(t, manualHost, 2)
	for name, before := range map[string][][]byte{
		"after a good pair":               {goodKey},
		"after a bad pair":                {fixedKey},
		"after a good pair and a bad one": {goodKey, fixedKey},
	} {
		t.Run(name, func(t *testing.T) {
			h := newManualTLS(t, nil, exposed("api", "", manualMode("api-tls")))
			for _, key := range before {
				h.put("api-tls", good, key)
				h.wait(1)
			}
			h.drop("api-tls")
			h.put("api-tls", fixed, fixedKey)
			h.wait(1)
			h.served(fixed, "after the secret was created again")
		})
	}
	t.Run("bad again is reported again", func(t *testing.T) {
		h := newManualTLS(t, nil, exposed("api", "", manualMode("api-tls")))
		h.put("api-tls", good, fixedKey)
		h.wait(1)
		h.drop("api-tls")
		h.put("api-tls", fixed, goodKey)
		h.wait(3)
		assert.Len(t, h.logs.matching("do not load as a pair"), 2)
		assert.Zero(t, h.certs.writes.Load())
	})
}

// Pointing a service at another secret, then back, uses the one it names,
// though all are at version 1.
func TestManualTLS_RepointingAtAnotherSecretUsesIt(t *testing.T) {
	a, aKey := selfSigned(t, manualHost, 1)
	b, bKey := selfSigned(t, manualHost, 2)
	h := newManualTLS(t, nil, exposed("api", "", manualMode("a-tls")))
	h.put("a-tls", a, aKey)
	h.put("b-tls", b, bKey)
	h.put("bad-tls", a, bKey)
	h.wait(1)
	h.served(a, "at first")
	h.repoint("api", "b-tls")
	h.served(b, "after moving to b-tls")
	h.repoint("api", "bad-tls")
	h.served(b, "after moving to a secret that does not load")
	h.repoint("api", "a-tls")
	h.served(a, "after moving back to a-tls")
	assert.EqualValues(t, 3, h.certs.writes.Load(), "want one write per move to a pair that loads")
	assert.Len(t, h.logs.matching("do not load as a pair"), 1)
}

// A failed write to the cert store is tried again on the next pass.
func TestManualTLS_AFailedWriteIsRetried(t *testing.T) {
	good, goodKey := selfSigned(t, manualHost, 1)
	h := newManualTLS(t, nil, exposed("api", "", manualMode("api-tls")))
	h.certs.failing.Store(true)
	h.put("api-tls", good, goodKey)
	h.wait(3)
	h.certs.failing.Store(false)
	h.wait(1)
	h.served(good, "once the store recovered")
}

// A manual service whose secret does not load leaves the cert an ACME
// service on the same host was issued.
func TestManualTLS_ABadSecretLeavesAnACMECertOnTheSameHost(t *testing.T) {
	issued, issuedKey := selfSigned(t, manualHost, 1)
	other, _ := selfSigned(t, manualHost, 2)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := newManualTLS(t, iss,
		exposed("web", "/", &types.ExposeServiceTLS{Mode: types.ExposeTLSModeACME}),
		exposed("api", "/api", manualMode("api-tls")))
	require.Eventually(t, func() bool { return len(h.logs.matching("acme cert issued")) == 1 }, 10*time.Second, time.Millisecond)

	h.put("api-tls", other, issuedKey)
	h.wait(10)
	require.NotEmpty(t, h.logs.matching("do not load as a pair"))
	h.served(issued, "with a bad manual secret on the same host")
	assert.EqualValues(t, 1, h.certs.writes.Load(), "only the issuance writes")
	assert.EqualValues(t, 1, iss.calls.Load())
}

// A manual service listed before an ACME one on the same host stores its
// cert before the ACME request is submitted, so ACME reuses it. Submitted
// first, ACME would issue and overwrite it.
func TestManualTLS_AManualCertIsStoredBeforeACMEAsks(t *testing.T) {
	manual, manualKey := selfSigned(t, manualHost, 1)
	issued, issuedKey := selfSigned(t, manualHost, 2)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t,
		exposed("api", "/api", manualMode("api-tls")),
		exposed("web", "/", &types.ExposeServiceTLS{Mode: types.ExposeTLSModeACME}))
	h.certs.delay = 50 * time.Millisecond // leaves ACME time to issue, were it asked first
	h.put("api-tls", manual, manualKey)
	h.start(iss)
	h.wait(20)
	assert.Zero(t, iss.calls.Load(), "issued over a manual cert")
	h.served(manual, "with an ACME service on the same host")
}

// Two manual services share a host, with secrets at different versions.
// Neither makes the other's cert be written again every pass, and a service
// that goes away leaves the other's cert in use.
func TestManualTLS_ServicesSharingAHostSettle(t *testing.T) {
	web, webKey := selfSigned(t, manualHost, 1)
	api, apiKey := selfSigned(t, manualHost, 2)
	for name, key := range map[string][]byte{"both good": apiKey, "one bad": webKey} {
		t.Run(name, func(t *testing.T) {
			h := newManualTLS(t, nil,
				exposed("web", "/", manualMode("web-tls")),
				exposed("api", "/api", manualMode("api-tls")))
			h.put("web-tls", web, webKey)
			h.wait(1)
			h.put("api-tls", api, key)
			h.put("api-tls", api, key)
			h.wait(3)
			writes := h.certs.writes.Load()
			h.wait(10)
			assert.Equal(t, writes, h.certs.writes.Load(), "wrote again with nothing changed")

			require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "api"))
			h.wait(2)
			h.served(web, "once the other service is gone")
		})
	}
}

// A service goes away after its secret's new cert could not be stored. The
// cert it stored earlier is still in place, so the other service's must be
// stored over it.
func TestManualTLS_AServiceGoneAfterAFailedWriteGivesTheHostBack(t *testing.T) {
	web, webKey := selfSigned(t, manualHost, 1)
	api, apiKey := selfSigned(t, manualHost, 2)
	rotated, rotatedKey := selfSigned(t, manualHost, 3)
	h := newManualTLS(t, nil,
		exposed("web", "/", manualMode("web-tls")),
		exposed("api", "/api", manualMode("api-tls")))
	h.put("web-tls", web, webKey)
	h.wait(1)
	h.put("api-tls", api, apiKey)
	h.wait(1)
	h.served(api, "stored last")

	h.certs.failing.Store(true)
	h.put("api-tls", rotated, rotatedKey)
	h.wait(1)
	require.NotEmpty(t, h.logs.matching("cert store Set failed"))
	require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "api"))
	h.wait(1)
	h.certs.failing.Store(false)
	h.wait(1)
	h.served(web, "once the other service is gone")
}

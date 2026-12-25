package startup

import (
	"bytes"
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
// at the start of each reconcile pass. Reads of the secret named by
// failSecret fail, or of every secret if that is "*".
type passCountingStore struct {
	store.Store
	passes     atomic.Int64
	failSecret atomic.Value
	// onSecretRead, when set, sees how each read of a secret ended.
	onSecretRead func(name string, err error)
}

func (s *passCountingStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, out interface{}) error {
	if fail, _ := s.failSecret.Load().(string); rt == types.ResourceTypeSecret && (fail == "*" || fail == name) {
		return errors.New("file with ID: 3 not found") // Badger's words for corruption
	}
	err := s.Store.Get(ctx, rt, ns, name, out)
	if rt == types.ResourceTypeSecret && s.onSecretRead != nil {
		s.onSecretRead(name, err)
	}
	return err
}

func (s *passCountingStore) ListAll(ctx context.Context, rt types.ResourceType, out interface{}) error {
	if rt == types.ResourceTypeService {
		s.passes.Add(1)
	}
	return s.Store.ListAll(ctx, rt, out)
}

// writeCountingCerts counts writes to the persistent cert store, and fails
// them while failing is set, or after they land while failingLate is. Each
// write takes delay. onSet, when set, sees each write first.
type writeCountingCerts struct {
	acmesvc.CertStore
	writes      atomic.Int64
	failing     atomic.Bool
	failingLate atomic.Bool
	delay       time.Duration
	onSet       func(host string)
}

func (s *writeCountingCerts) Set(ctx context.Context, host string, cert, key []byte) error {
	s.writes.Add(1)
	if s.onSet != nil {
		s.onSet(host)
	}
	time.Sleep(s.delay)
	if s.failing.Load() {
		return errors.New("disk full")
	}
	err := s.CertStore.Set(ctx, host, cert, key)
	if s.failingLate.Load() {
		return errors.New("connection lost")
	}
	return err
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
	gate    *store.SecretKeyGate
	certs   *writeCountingCerts
	loader  *ingress.CertLoader
	router  *ingress.Router
	cas     *ingress.ClientCARegistry
	logs    *warnLog
	orch    *acmesvc.Orchestrator // nil unless started with an issuer
	retry   time.Duration         // ACME's retry delay, 20ms if unset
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
	gate := &store.SecretKeyGate{}
	st := &passCountingStore{Store: bs}
	h := &manualTLS{
		t:       t,
		st:      st,
		secrets: repos.NewSecretRepo(st, kek, limits, repos.WithKEKGate(gate)),
		gate:    gate,
		certs:   &writeCountingCerts{CertStore: acmesvc.NewBadgerCertStore(bs, kek, limits, repos.WithKEKGate(gate))},
		router:  ingress.NewRouter(),
		cas:     ingress.NewClientCARegistry(),
		logs:    &warnLog{},
	}
	h.loader = ingress.NewCertLoader(h.certs)
	for _, svc := range svcs {
		require.NoError(t, bs.Create(context.Background(), types.ResourceTypeService, svc.Namespace, svc.Name, svc))
	}
	return h
}

// start runs the controller, and an ACME orchestrator when iss is set, until
// the test ends or the returned func is called.
func (h *manualTLS) start(iss acmesvc.Issuer) (stop func()) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	shim := acmeCertStoreWithReload{store: h.certs, loader: h.loader}
	logger := log.NewLogger(log.WithOutput(h.logs))
	var wg sync.WaitGroup
	cfg := ingressctl.Config{
		Router: h.router, Store: h.st, Secrets: h.secrets, Certs: shim, ClientCAs: h.cas,
		Logger: logger, ReconcilePeriod: 5 * time.Millisecond,
	}
	if iss != nil {
		if h.retry == 0 {
			h.retry = 20 * time.Millisecond
		}
		orch := acmesvc.New(acmesvc.Config{Issuer: iss, Certs: shim, Status: nopStatus{}, Logger: logger,
			Retry: acmesvc.RetryPolicy{Initial: h.retry, Max: h.retry}})
		h.orch, cfg.ACME = orch, orch
		wg.Add(1)
		go func() { defer wg.Done(); _ = orch.Run(ctx) }()
	}
	ictl := ingressctl.New(cfg)
	wg.Add(1)
	go func() { defer wg.Done(); ictl.Run(ctx) }()
	stop = func() { cancel(); wg.Wait() }
	h.t.Cleanup(stop)
	return stop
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

// putUnderAnotherKey stores a secret that the harness's master key can't open.
func (h *manualTLS) putUnderAnotherKey(name string, cert, key []byte) {
	h.t.Helper()
	other := repos.NewSecretRepo(h.st, repos.WithKEKBytes(bytes.Repeat([]byte{1}, 32)),
		repos.WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}))
	require.NoError(h.t, other.Create(context.Background(), &types.Secret{Name: name, Namespace: "prod", Type: "static",
		Data: map[string]string{"tls.crt": string(cert), "tls.key": string(key)}}))
	_, err := h.secrets.Get(context.Background(), "prod", name)
	require.ErrorIs(h.t, err, repos.ErrUndecryptable)
}

func (h *manualTLS) add(svc *types.Service) {
	h.t.Helper()
	require.NoError(h.t, h.st.Create(context.Background(), types.ResourceTypeService, svc.Namespace, svc.Name, svc))
}

func (h *manualTLS) drop(name string) {
	h.t.Helper()
	require.NoError(h.t, h.secrets.Delete(context.Background(), "prod", name))
}

// repoint makes service use secret, and waits for a pass to act on it.
func (h *manualTLS) repoint(service, secret string) {
	h.t.Helper()
	h.change(service, func(svc *types.Service) { svc.Expose.TLS.Secret = secret })
}

// change edits service, and waits for a pass to act on it.
func (h *manualTLS) change(service string, edit func(*types.Service)) {
	h.t.Helper()
	var svc types.Service
	require.NoError(h.t, h.st.UpdateFunc(context.Background(), types.ResourceTypeService, "prod", service, &svc, func() error {
		edit(&svc)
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

// ACME is not asked for a cert on a host with a manual one, even while that
// one is still being stored.
func TestManualTLS_AManualCertKeepsACMEFromIssuing(t *testing.T) {
	manual, manualKey := selfSigned(t, manualHost, 1)
	issued, issuedKey := selfSigned(t, manualHost, 2)
	iss := &countingIssuer{cert: issued, key: issuedKey}
	h := openManualTLS(t,
		exposed("api", "/api", manualMode("api-tls")),
		exposed("web", "/", &types.ExposeServiceTLS{Mode: types.ExposeTLSModeACME}))
	h.certs.delay = 50 * time.Millisecond // leaves ACME time to issue, were it asked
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

// A write that fails may still have landed. When the service whose cert it
// replaced comes back, that cert is written again.
func TestManualTLS_AFailedWriteThatLandedIsReplaced(t *testing.T) {
	first, firstKey := selfSigned(t, manualHost, 1)
	second, secondKey := selfSigned(t, manualHost, 2)
	a, b := exposed("a", "/a", manualMode("a-tls")), exposed("b", "/b", manualMode("b-tls"))
	h := openManualTLS(t, a, b)
	h.put("a-tls", first, firstKey)
	h.put("b-tls", second, secondKey)
	h.start(nil)
	h.wait(2)
	h.certs.failingLate.Store(true)
	require.NoError(t, h.st.Delete(context.Background(), types.ResourceTypeService, "prod", "a"))
	h.wait(2)
	h.add(a)
	h.wait(1)
	h.certs.failingLate.Store(false)
	h.wait(2)
	h.served(first, "once its service is back")
}

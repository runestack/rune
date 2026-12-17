package acme

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var garbageCert = []byte("-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydA==\n-----END CERTIFICATE-----\n")

func garbageIssuer(t *testing.T, n int) *fakeIssuer {
	iss := &fakeIssuer{}
	for i := 0; i < n; i++ {
		iss.push(fakeScript{cert: garbageCert, key: makeKey(t)})
	}
	return iss
}

// runRestarts runs n restarts of the orchestrator over certs, each
// submitting req and ticking past several backoffs.
func runRestarts(t *testing.T, n int, iss Issuer, certs CertStore, req Request, now *time.Time) types.IngressCertStatus {
	t.Helper()
	var got types.IngressCertStatus
	for restart := 0; restart < n; restart++ {
		o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return *now })
		o.Submit(req)
		for i := 0; i < 3; i++ {
			tick(o)
			*now = now.Add(time.Hour) // past any backoff
		}
		got, _ = o.Status(req)
	}
	return got
}

// A CA returning certs the parser rejects gets one issuance however often
// runed restarts: the refusal is recorded beside the cert, and every
// restart reads it before issuing.
func TestOrchestrator_ACrashLoopWithAGarbageCAIssuesOnce(t *testing.T) {
	const host = "api.example.com"
	req := Request{Namespace: "prod", Name: "api", Host: host}
	t.Run("first issuance", func(t *testing.T) {
		now := time.Now()
		iss := garbageIssuer(t, 10)
		certs := NewMemCertStore()
		got := runRestarts(t, 5, iss, certs, req, &now)
		assert.EqualValues(t, 1, iss.calls.Load())
		assert.Equal(t, types.IngressCertFailed, got.State)
		assert.Contains(t, got.LastError, "issued cert for "+host+" cannot be used")
		assert.Contains(t, got.LastError, "rune delete secret "+certNameFor(host)+" -n system")
		assert.Contains(t, got.LastError, "also deletes the cert stored for "+host)
		_, _, err := certs.Get(context.Background(), host)
		assert.ErrorIs(t, err, ErrEmptyCertRecord, "a refused cert was stored")
	})
	t.Run("renewal", func(t *testing.T) {
		now := time.Now()
		old := makeCert(t, now.Add(20*24*time.Hour)) // inside the renewal window
		certs := NewMemCertStore()
		require.NoError(t, certs.Set(context.Background(), host, old, makeKey(t)))
		iss := garbageIssuer(t, 10)
		runRestarts(t, 5, iss, certs, req, &now)
		assert.EqualValues(t, 1, iss.calls.Load())
		stored, _, err := certs.Get(context.Background(), host)
		require.NoError(t, err)
		assert.Equal(t, old, stored, "the refused cert replaced the one being served")
	})
}

// The recovery the reason gives, deleting the record, leads to exactly one
// issuance.
func TestOrchestrator_TheRecoveryCommandIssuesOnce(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	const host = "api.example.com"
	req := Request{Namespace: "prod", Name: "api", Host: host}
	certs := NewMemCertStore()
	iss := garbageIssuer(t, 1)
	fresh := makeCert(t, now.Add(90*24*time.Hour))
	iss.push(fakeScript{cert: fresh, key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	runRestarts(t, 2, iss, certs, req, &now)
	require.EqualValues(t, 1, iss.calls.Load())

	require.NoError(t, certs.Delete(ctx, host))
	got := runRestarts(t, 2, iss, certs, req, &now)
	assert.EqualValues(t, 2, iss.calls.Load())
	assert.Equal(t, types.IngressCertIssued, got.State)
	stored, _, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, fresh, stored)
	reason, err := certs.Rejection(ctx, host)
	require.NoError(t, err)
	assert.Empty(t, reason, "a stored cert leaves no refusal behind")
}

// unrecordableCerts fails Reject while failing is set.
type unrecordableCerts struct {
	CertStore
	failing bool
}

func (c *unrecordableCerts) Reject(ctx context.Context, host, reason string) error {
	if c.failing {
		return errors.New("disk full")
	}
	return c.CertStore.Reject(ctx, host, reason)
}

// A refusal the store could not record still blocks issuance, and is
// recorded once the store accepts it.
func TestOrchestrator_AnUnrecordedRefusalStillBlocksIssuance(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	const host = "api.example.com"
	certs := &unrecordableCerts{CertStore: NewMemCertStore(), failing: true}
	iss := garbageIssuer(t, 5)
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	for i := 0; i < 3; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	assert.EqualValues(t, 1, iss.calls.Load())

	certs.failing = false
	tick(o)
	reason, err := certs.Rejection(context.Background(), host)
	require.NoError(t, err)
	assert.Contains(t, reason, "cannot be used")
	assert.EqualValues(t, 1, iss.calls.Load())
}

// A stored cert that cannot be parsed, written by something other than the
// orchestrator, is not issued over until removed.
func TestOrchestrator_AnUnparseableStoredCertBlocksIssuanceUntilRemoved(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	certs := NewMemCertStore()
	require.NoError(t, certs.Set(ctx, host, garbageCert, makeKey(t)))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	for i := 0; i < 3; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	assert.Zero(t, iss.calls.Load(), "issued over a cert that cannot be parsed")
	got, _ := o.Status(req)
	assert.Equal(t, types.IngressCertFailed, got.State)
	assert.Contains(t, got.LastError, "stored cert for "+host+" cannot be used")

	require.NoError(t, certs.Delete(ctx, host))
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
	got, _ = o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
}

// A held cert that cannot be parsed is not written back: the next attempt
// issues afresh.
func TestOrchestrator_AnUnparseableHeldCertIsDropped(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	const host = "api.example.com"
	iss := &fakeIssuer{}
	fresh := makeCert(t, now.Add(90*24*time.Hour))
	iss.push(fakeScript{cert: fresh, key: makeKey(t)})
	certs := NewMemCertStore()
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}
	o.Submit(req)
	o.mu.Lock()
	s := o.requests[req.Key()]
	s.unstoredCert, s.unstoredKey = garbageCert, makeKey(t)
	o.mu.Unlock()

	tick(o)
	stored, _, err := certs.Get(context.Background(), host)
	require.NoError(t, err)
	assert.Equal(t, fresh, stored, "wrote the held cert that cannot be parsed")
}

// A record missing its cert or key is replaced by one issuance.
func TestOrchestrator_AnEmptyRecordIsReplacedOnce(t *testing.T) {
	ctx := context.Background()
	const host = "api.example.com"
	for _, empty := range []string{"cert", "key"} {
		now := time.Now()
		clock := func() time.Time { return now }
		certs := NewMemCertStore()
		cert, key := makeCert(t, now.Add(90*24*time.Hour)), makeKey(t)
		if empty == "cert" {
			require.NoError(t, certs.Set(ctx, host, nil, key))
		} else {
			require.NoError(t, certs.Set(ctx, host, cert, nil))
		}
		_, _, err := certs.Get(ctx, host)
		require.ErrorIs(t, err, ErrEmptyCertRecord)

		fresh := makeCert(t, now.Add(90*24*time.Hour))
		iss := &fakeIssuer{}
		iss.push(fakeScript{cert: fresh, key: makeKey(t)})
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
		o := newOrch(t, iss, certs, newFakeStatus(), clock)
		req := Request{Namespace: "prod", Name: "api", Host: host}

		o.Submit(req)
		for i := 0; i < 3; i++ {
			tick(o)
			now = now.Add(time.Hour)
		}
		assert.EqualValues(t, 1, iss.calls.Load(), "empty %s", empty)
		got, _ := o.Status(req)
		assert.Equal(t, types.IngressCertIssued, got.State, "empty %s", empty)
		stored, _, err := certs.Get(ctx, host)
		require.NoError(t, err)
		assert.Equal(t, fresh, stored)
	}
}

// A tick between Submit's read and its use may refuse a cert. Submit's
// older read must not then reopen issuance.
func TestOrchestrator_AStaleSubmitReadDoesNotReopenIssuance(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	iss := garbageIssuer(t, 2)
	o := newOrch(t, iss, NewMemCertStore(), newFakeStatus(), clock)
	o.afterSubmitRead = func() { tick(o) }
	req := Request{Namespace: "prod", Name: "api", Host: "api.example.com"}

	o.Submit(req)
	require.EqualValues(t, 1, iss.calls.Load())
	for i := 0; i < 3; i++ {
		now = now.Add(time.Hour)
		tick(o)
	}
	assert.EqualValues(t, 1, iss.calls.Load(), "issued again after Submit applied its stale read")
}

func TestBadgerCertStore_AnEmptyRecordIsAnError(t *testing.T) {
	ctx := context.Background()
	certs, _ := newFailingCertStore(t)
	const host = "api.example.com"
	require.NoError(t, certs.Set(ctx, host, makeCert(t, time.Now().Add(time.Hour)), nil))
	_, _, err := certs.Get(ctx, host)
	assert.ErrorIs(t, err, ErrEmptyCertRecord)
}

// A refusal is recorded beside the stored cert without changing it; a
// later Set clears it, and so does Delete.
func TestBadgerCertStore_ARefusalLeavesTheCert(t *testing.T) {
	ctx := context.Background()
	certs, _ := newFailingCertStore(t)
	const host = "api.example.com"
	cert, key := makeCert(t, time.Now().Add(time.Hour)), makeKey(t)

	reason, err := certs.Rejection(ctx, host)
	require.NoError(t, err)
	assert.Empty(t, reason)

	require.NoError(t, certs.Set(ctx, host, cert, key))
	require.NoError(t, certs.Reject(ctx, host, "issued cert cannot be parsed"))
	gotCert, gotKey, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, cert, gotCert)
	assert.Equal(t, key, gotKey)
	reason, err = certs.Rejection(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, "issued cert cannot be parsed", reason)

	require.NoError(t, certs.Set(ctx, host, cert, key))
	reason, err = certs.Rejection(ctx, host)
	require.NoError(t, err)
	assert.Empty(t, reason, "Set left the refusal")

	require.NoError(t, certs.Reject(ctx, host, "again"))
	require.NoError(t, certs.Delete(ctx, host))
	reason, err = certs.Rejection(ctx, host)
	require.NoError(t, err)
	assert.Empty(t, reason, "Delete left the refusal")

	// With no cert stored, a refusal reads as an empty record.
	require.NoError(t, certs.Reject(ctx, "other.example.com", "refused"))
	_, _, err = certs.Get(ctx, "other.example.com")
	assert.ErrorIs(t, err, ErrEmptyCertRecord)
}

// If the refusal could not be recorded and the operator then deletes the
// record, the retry must not recreate it: one new issuance follows.
func TestOrchestrator_ADeleteAfterAnUnrecordedRefusalIssuesOnce(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	mem := NewMemCertStore()
	require.NoError(t, mem.Set(ctx, host, makeCert(t, now.Add(20*24*time.Hour)), makeKey(t))) // renewal due
	certs := &unrecordableCerts{CertStore: mem, failing: true}
	iss := garbageIssuer(t, 1)
	fresh := makeCert(t, now.Add(90*24*time.Hour))
	iss.push(fakeScript{cert: fresh, key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	for i := 0; i < 3; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	require.EqualValues(t, 1, iss.calls.Load())

	certs.failing = false
	require.NoError(t, mem.Delete(ctx, host))
	for i := 0; i < 3; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	assert.EqualValues(t, 2, iss.calls.Load())
	got, _ := o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
	stored, _, err := mem.Get(ctx, host)
	require.NoError(t, err, "the retry recreated a refusal-only record over the delete")
	assert.Equal(t, fresh, stored)
}

// otherKey returns a key that matches no makeCert cert.
func otherKey(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// A cert that parses but does not match its key would fail to load in the
// ingress; it is refused like an unparseable one, and the old cert stays.
func TestOrchestrator_ACertThatDoesNotMatchItsKeyIsRefused(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	const host = "api.example.com"
	certs := NewMemCertStore()
	old := makeCert(t, now.Add(20*24*time.Hour)) // renewal due
	require.NoError(t, certs.Set(ctx, host, old, makeKey(t)))
	wrongKey := otherKey(t)
	iss := &fakeIssuer{}
	for i := 0; i < 5; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: wrongKey})
	}
	req := Request{Namespace: "prod", Name: "api", Host: host}

	got := runRestarts(t, 3, iss, certs, req, &now)
	assert.EqualValues(t, 1, iss.calls.Load())
	assert.Equal(t, types.IngressCertFailed, got.State)
	assert.Contains(t, got.LastError, "cannot be used")
	stored, _, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, old, stored, "a cert that does not match its key replaced the old one")
}

// A stored cert that does not match its key cannot be served. It is neither
// reused as Issued nor issued over, across restarts, until it is deleted.
func TestOrchestrator_AStoredCertThatDoesNotMatchItsKeyIsRefused(t *testing.T) {
	for name, left := range map[string]time.Duration{
		"live":        80 * 24 * time.Hour,
		"renewal due": 20 * 24 * time.Hour,
		"expired":     -24 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			ctx := context.Background()
			const host = "api.example.com"
			certs := NewMemCertStore()
			require.NoError(t, certs.Set(ctx, host, makeCert(t, now.Add(left)), otherKey(t)))
			iss := &fakeIssuer{}
			for i := 0; i < 3; i++ {
				iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
			}
			req := Request{Namespace: "prod", Name: "api", Host: host}

			got := runRestarts(t, 3, iss, certs, req, &now)
			assert.Zero(t, iss.calls.Load(), "issued over a stored cert that does not match its key")
			assert.Equal(t, types.IngressCertFailed, got.State)
			assert.Contains(t, got.LastError, "stored cert for "+host+" cannot be used")
			assert.Contains(t, got.LastError, "rune delete secret "+certNameFor(host)+" -n "+CertNamespace)

			require.NoError(t, certs.Delete(ctx, host))
			got = runRestarts(t, 3, iss, certs, req, &now)
			assert.EqualValues(t, 1, iss.calls.Load())
			assert.Equal(t, types.IngressCertIssued, got.State)
		})
	}
}

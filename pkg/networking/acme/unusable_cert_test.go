package acme

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var garbageCert = []byte("-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydA==\n-----END CERTIFICATE-----\n")

// A cert that cannot be parsed is stored and the request fails, so neither
// a retry nor a restart orders another: a cert the parser rejects would be
// rejected again on every issuance, each one spending the ACME rate limit.
func TestOrchestrator_AnUnparseableIssuedCertIsIssuedOnceAcrossRestarts(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	const host = "api.example.com"
	certs := NewMemCertStore()
	iss := &fakeIssuer{}
	for i := 0; i < 10; i++ {
		iss.push(fakeScript{cert: garbageCert, key: makeKey(t)})
	}
	req := Request{Namespace: "prod", Name: "api", Host: host}

	for restart := 0; restart < 4; restart++ {
		o := newOrch(t, iss, certs, newFakeStatus(), clock)
		o.Submit(req)
		for i := 0; i < 3; i++ {
			tick(o)
			if restart == 0 && i == 0 {
				got, _ := o.Status(req)
				assert.Contains(t, got.LastError, "issued cert for "+host+" cannot be parsed")
			}
			now = now.Add(time.Hour) // past any backoff
		}
		got, _ := o.Status(req)
		assert.Equal(t, types.IngressCertFailed, got.State, "restart %d", restart)
		assert.Contains(t, got.LastError, "stored cert for "+host+" cannot be parsed", "restart %d", restart)
		assert.Contains(t, got.LastError, "rune delete secret "+certNameFor(host)+" -n system", "restart %d", restart)
		assert.Nil(t, got.ExpiresAt, "restart %d", restart)
	}
	assert.EqualValues(t, 1, iss.calls.Load(), "issued again over a cert that cannot be parsed")
}

// Removing an unparseable stored cert lets issuance go ahead.
func TestOrchestrator_AnUnparseableStoredCertBlocksIssuanceUntilRemoved(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	certs := NewMemCertStore()
	require.NoError(t, certs.Set(ctx, host, garbageCert, makeKey(t)))
	iss := &fakeIssuer{}
	fresh := makeCert(t, now.Add(90*24*time.Hour))
	iss.push(fakeScript{cert: fresh, key: makeKey(t)})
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
	assert.Contains(t, got.LastError, "stored cert for "+host+" cannot be parsed")

	require.NoError(t, certs.Delete(ctx, host))
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
	got, _ = o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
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

func TestBadgerCertStore_AnEmptyRecordIsAnError(t *testing.T) {
	ctx := context.Background()
	certs, _ := newFailingCertStore(t)
	const host = "api.example.com"
	require.NoError(t, certs.Set(ctx, host, makeCert(t, time.Now().Add(time.Hour)), nil))
	_, _, err := certs.Get(ctx, host)
	assert.ErrorIs(t, err, ErrEmptyCertRecord)
}

// writeThenFailCerts writes on Set but reports failure, as the node's shim
// does when the ingress cannot load the cert it just stored.
type writeThenFailCerts struct{ CertStore }

func (c writeThenFailCerts) Set(ctx context.Context, host string, cert, key []byte) error {
	if err := c.CertStore.Set(ctx, host, cert, key); err != nil {
		return err
	}
	if _, err := certNotAfter(cert); err != nil {
		return errors.New("ingress: parse cert: " + err.Error())
	}
	return nil
}

// Through the node's shim an unparseable cert is stored but reported as a
// failed write, so the orchestrator holds it. The recovery the failure
// reason gives must still work: once the record is removed, the next retry
// issues afresh instead of writing the held cert back.
func TestOrchestrator_RemovingAnUnparseableRecordIssuesAfreshThroughTheShim(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	mem := NewMemCertStore()
	fresh := makeCert(t, now.Add(90*24*time.Hour))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: garbageCert, key: makeKey(t)})
	iss.push(fakeScript{cert: fresh, key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, writeThenFailCerts{mem}, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	for i := 0; i < 3; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	require.EqualValues(t, 1, iss.calls.Load())
	got, _ := o.Status(req)
	require.Equal(t, types.IngressCertFailed, got.State)

	require.NoError(t, mem.Delete(ctx, host))
	for i := 0; i < 3; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	assert.EqualValues(t, 2, iss.calls.Load(), "the held unparseable cert was written back instead")
	got, _ = o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
	stored, _, err := mem.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, fresh, stored)
}

// A tick between Submit's read and its use may issue a cert that cannot be
// parsed. Submit's older read of "no cert" must not then clear the probe
// that keeps the next retry from issuing again.
func TestOrchestrator_AStaleSubmitReadDoesNotReopenIssuance(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: garbageCert, key: makeKey(t)})
	iss.push(fakeScript{cert: garbageCert, key: makeKey(t)})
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

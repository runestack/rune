package acme

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sharedHost = "api.example.com"

// shareHost submits n services that expose sharedHost.
func shareHost(o *Orchestrator, n int) []Request {
	reqs := make([]Request, n)
	for i := range reqs {
		reqs[i] = Request{Namespace: "prod", Name: fmt.Sprintf("svc-%d", i), Host: sharedHost}
		o.Submit(reqs[i])
	}
	return reqs
}

// settle ticks past several backoffs.
func settle(o *Orchestrator, now *time.Time) {
	for i := 0; i < 4; i++ {
		tick(o)
		*now = now.Add(time.Minute)
	}
}

func assertAll(t *testing.T, o *Orchestrator, reqs []Request, want types.IngressCertState) {
	t.Helper()
	for _, r := range reqs {
		got, _ := o.Status(r)
		assert.Equal(t, want, got.State, r.Name)
	}
}

// Services sharing a host renew it once between them. One issuance each
// would pass the weekly duplicate-certificate limit with six.
func TestOrchestrator_ServicesSharingAHostRenewOnce(t *testing.T) {
	for _, n := range []int{1, 6} {
		t.Run(fmt.Sprintf("%d services", n), func(t *testing.T) {
			now := time.Now()
			ctx := context.Background()
			certs := NewMemCertStore()
			last := makeCert(t, now.Add(90*24*time.Hour))
			require.NoError(t, certs.Set(ctx, sharedHost, last, makeKey(t)))
			iss := &fakeIssuer{}
			for i := 1; i <= 2*n+1; i++ {
				iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+80*i)*24*time.Hour)), key: makeKey(t)})
			}
			o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
			reqs := shareHost(o, n)
			settle(o, &now)
			require.Zero(t, iss.calls.Load(), "issued over a live cert")

			for renewal := 1; renewal <= 2; renewal++ {
				now = now.Add(80 * 24 * time.Hour)
				settle(o, &now)
				assert.EqualValues(t, renewal, iss.calls.Load(), "after renewal %d", renewal)
				assertAll(t, o, reqs, types.IngressCertIssued)
				stored, _, err := certs.Get(ctx, sharedHost)
				require.NoError(t, err)
				assert.NotEqual(t, last, stored, "renewal %d stored nothing new", renewal)
				last = stored
			}
		})
	}
}

// One service's refused renewal stops the others on the host, which keeps
// its old cert.
func TestOrchestrator_ARefusedRenewalStopsTheHostsOtherServices(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	certs := NewMemCertStore()
	old := makeCert(t, now.Add(90*24*time.Hour))
	require.NoError(t, certs.Set(ctx, sharedHost, old, makeKey(t)))
	iss := garbageIssuer(t, 30)
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	reqs := shareHost(o, 6)
	settle(o, &now)

	now = now.Add(61 * 24 * time.Hour)
	settle(o, &now)
	assert.EqualValues(t, 1, iss.calls.Load())
	assertAll(t, o, reqs, types.IngressCertFailed)
	stored, _, err := certs.Get(ctx, sharedHost)
	require.NoError(t, err)
	assert.Equal(t, old, stored)
}

// refusalStore fails Reject and Get while the matching flag is set.
type refusalStore struct {
	CertStore
	failReject, failGet bool
}

func (c *refusalStore) Reject(ctx context.Context, host, reason string) error {
	if c.failReject {
		return errors.New("disk full")
	}
	return c.CertStore.Reject(ctx, host, reason)
}

func (c *refusalStore) Get(ctx context.Context, host string) ([]byte, []byte, error) {
	if c.failGet {
		return nil, nil, errors.New("disk error")
	}
	return c.CertStore.Get(ctx, host)
}

// A refusal that could not be recorded is dropped once another service on
// the host has renewed the cert. Recorded late, even because the store could
// not be read first, it would block that cert's next renewal.
func TestOrchestrator_ALateRefusalDoesNotBlockARenewedCert(t *testing.T) {
	for name, unreadable := range map[string]bool{"readable": false, "unreadable at first": true} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			ctx := context.Background()
			mem := NewMemCertStore()
			require.NoError(t, mem.Set(ctx, sharedHost, makeCert(t, now.Add(90*24*time.Hour)), makeKey(t)))
			certs := &refusalStore{CertStore: mem, failReject: true}
			iss := garbageIssuer(t, 1)
			for i := 1; i <= 5; i++ {
				iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(80+80*i)*24*time.Hour)), key: makeKey(t)})
			}
			o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
			reqs := shareHost(o, 2)
			settle(o, &now)

			now = now.Add(61 * 24 * time.Hour)
			tick(o) // both fall due
			tick(o) // one service's renewal is refused, the other's succeeds
			require.EqualValues(t, 2, iss.calls.Load())
			certs.failReject, certs.failGet = false, unreadable
			now = now.Add(time.Minute)
			tick(o)
			certs.failGet = false
			now = now.Add(time.Minute)
			settle(o, &now)
			assertAll(t, o, reqs, types.IngressCertIssued)
			reason, err := mem.Rejection(ctx, sharedHost)
			require.NoError(t, err)
			assert.Empty(t, reason, "recorded a refusal beside a good cert")

			now = now.Add(80 * 24 * time.Hour)
			settle(o, &now)
			assert.EqualValues(t, 3, iss.calls.Load(), "the next renewal did not issue once")
			assertAll(t, o, reqs, types.IngressCertIssued)
		})
	}
}

// Only a cert that can be served lifts a pending refusal.
func TestOrchestrator_AMismatchedPairDoesNotLiftAPendingRefusal(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	mem := NewMemCertStore()
	certs := &unrecordableCerts{CertStore: mem, failing: true}
	iss := garbageIssuer(t, 5)
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	reqs := shareHost(o, 1)
	tick(o)
	require.EqualValues(t, 1, iss.calls.Load())

	require.NoError(t, mem.Set(ctx, sharedHost, makeCert(t, now.Add(90*24*time.Hour)), otherKey(t)))
	now = now.Add(time.Minute)
	settle(o, &now)
	assert.EqualValues(t, 1, iss.calls.Load())
	assertAll(t, o, reqs, types.IngressCertFailed)
}

// A refusal not recorded yet survives a failed store read, which is what the
// status then shows.
func TestOrchestrator_AFailedReadKeepsARefusalPending(t *testing.T) {
	now := time.Now()
	mem := NewMemCertStore()
	certs := &refusalStore{CertStore: mem, failReject: true}
	iss := garbageIssuer(t, 5)
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	reqs := shareHost(o, 1)
	tick(o)
	require.EqualValues(t, 1, iss.calls.Load())

	certs.failReject, certs.failGet = false, true
	now = now.Add(time.Minute)
	tick(o)
	got, _ := o.Status(reqs[0])
	assert.Equal(t, types.IngressCertFailed, got.State)
	assert.Contains(t, got.LastError, "disk error")

	certs.failGet = false
	now = now.Add(time.Minute)
	settle(o, &now)
	assert.EqualValues(t, 1, iss.calls.Load(), "issued again after a refusal")
	reason, err := mem.Rejection(context.Background(), sharedHost)
	require.NoError(t, err)
	assert.NotEmpty(t, reason, "the refusal was never recorded")
}

// An empty record does not keep a refusal pending. Left pending, it would
// be recorded again after the operator deleted the record.
func TestOrchestrator_ARefusalIsRecordedOverAnEmptyRecord(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	mem := NewMemCertStore()
	certs := &refusalStore{CertStore: mem, failReject: true}
	iss := garbageIssuer(t, 1)
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	reqs := shareHost(o, 1)
	tick(o)
	certs.failReject = false
	require.NoError(t, mem.Reject(ctx, sharedHost, "refused for another service"))
	_, _, err := mem.Get(ctx, sharedHost)
	require.ErrorIs(t, err, ErrEmptyCertRecord)
	now = now.Add(time.Minute)
	settle(o, &now)
	require.EqualValues(t, 1, iss.calls.Load())

	require.NoError(t, mem.Delete(ctx, sharedHost))
	now = now.Add(time.Minute)
	settle(o, &now)
	assert.EqualValues(t, 2, iss.calls.Load())
	assertAll(t, o, reqs, types.IngressCertIssued)
}

// Issuance that failed for every service on a host succeeds once, not once
// each: a retry finds the cert the first of them got.
func TestOrchestrator_ServicesSharingAHostRetryAFailedIssuanceOnce(t *testing.T) {
	now := time.Now()
	iss := &fakeIssuer{}
	for i := 0; i < 6; i++ {
		iss.push(fakeScript{err: errors.New("acme unavailable")})
	}
	for i := 0; i < 6; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	}
	o := newOrch(t, iss, NewMemCertStore(), newFakeStatus(), func() time.Time { return now })
	reqs := shareHost(o, 6)
	tick(o)
	require.EqualValues(t, 6, iss.calls.Load())
	assertAll(t, o, reqs, types.IngressCertFailed)

	now = now.Add(time.Minute)
	settle(o, &now)
	assert.EqualValues(t, 7, iss.calls.Load())
	assertAll(t, o, reqs, types.IngressCertIssued)
}

// A pair written while the request is Issued is read at renewal: one that
// does not load is refused, not issued over, and a live one is kept.
func TestOrchestrator_ARenewalReadsWhatWasStoredSince(t *testing.T) {
	for name, tc := range map[string]struct {
		key    func(*testing.T) []byte
		state  types.IngressCertState
		reused []string
	}{
		"mismatched": {otherKey, types.IngressCertFailed, nil},
		"live":       {makeKey, types.IngressCertIssued, []string{sharedHost}},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			ctx := context.Background()
			certs := NewMemCertStore()
			require.NoError(t, certs.Set(ctx, sharedHost, makeCert(t, now.Add(90*24*time.Hour)), makeKey(t)))
			iss := &fakeIssuer{}
			for i := 0; i < 5; i++ {
				iss.push(fakeScript{cert: makeCert(t, now.Add(200*24*time.Hour)), key: makeKey(t)})
			}
			o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
			reqs := shareHost(o, 1)
			settle(o, &now)
			var reused []string
			o.cfg.Reused = func(_ context.Context, host string) { reused = append(reused, host) }

			replaced := makeCert(t, now.Add(180*24*time.Hour))
			require.NoError(t, certs.Set(ctx, sharedHost, replaced, tc.key(t)))
			now = now.Add(61 * 24 * time.Hour)
			settle(o, &now)
			assert.Zero(t, iss.calls.Load())
			assertAll(t, o, reqs, tc.state)
			assert.Equal(t, tc.reused, reused)
			stored, _, err := certs.Get(ctx, sharedHost)
			require.NoError(t, err)
			assert.Equal(t, replaced, stored)
		})
	}
}

// A renewal waits for a store read that succeeds, then issues once.
func TestOrchestrator_ARenewalWaitsForTheStore(t *testing.T) {
	now := time.Now()
	mem := NewMemCertStore()
	require.NoError(t, mem.Set(context.Background(), sharedHost, makeCert(t, now.Add(90*24*time.Hour)), makeKey(t)))
	certs := &flakyCerts{CertStore: mem}
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(200*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	reqs := shareHost(o, 1)
	settle(o, &now)

	now = now.Add(61 * 24 * time.Hour)
	certs.failure = errors.New("disk error")
	settle(o, &now)
	assert.Zero(t, iss.calls.Load(), "issued without reading the store")
	certs.failure = nil
	settle(o, &now)
	assert.EqualValues(t, 1, iss.calls.Load())
	assertAll(t, o, reqs, types.IngressCertIssued)
}

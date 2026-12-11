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

// unwritableCerts reads fine but fails every Set while setErr is set.
type unwritableCerts struct {
	CertStore
	setErr error
	sets   int
}

func (c *unwritableCerts) Set(ctx context.Context, host string, cert, key []byte) error {
	c.sets++
	if c.setErr != nil {
		return c.setErr
	}
	return c.CertStore.Set(ctx, host, cert, key)
}

// A store that cannot be written must not get a new cert on every retry:
// each issuance counts against the ACME duplicate-certificate limit. The
// retry writes the cert already issued.
func TestOrchestrator_AFailedWriteRetriesTheWriteNotTheIssuance(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	issued := makeCert(t, now.Add(90*24*time.Hour))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: issued, key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	certs := &unwritableCerts{CertStore: NewMemCertStore(), setErr: errors.New("disk full")}
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	for i := 0; i < 5; i++ {
		tick(o)
		now = now.Add(time.Hour) // past any backoff
	}
	assert.EqualValues(t, 1, iss.calls.Load(), "issued again for a failed write")
	assert.Equal(t, 5, certs.sets, "every retry writes")
	got, _ := o.Status(req)
	assert.Equal(t, types.IngressCertFailed, got.State)

	certs.setErr = nil
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
	got, _ = o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
	stored, _, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, issued, stored, "the cert stored is the one issued first")
}

// A held cert that expired while the store was failing is not written: the
// next attempt issues a new one.
func TestOrchestrator_AnExpiredUnstoredCertIsIssuedAgain(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(time.Hour)), key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	certs := &unwritableCerts{CertStore: NewMemCertStore(), setErr: errors.New("disk full")}
	o := newOrch(t, iss, certs, newFakeStatus(), clock)

	o.Submit(Request{Namespace: "prod", Name: "api", Host: "api.example.com"})
	tick(o)
	require.EqualValues(t, 1, iss.calls.Load())

	certs.setErr = nil
	now = now.Add(2 * time.Hour)
	tick(o)
	assert.EqualValues(t, 2, iss.calls.Load(), "wrote a cert that had expired")
}

// Once the held cert is stored, or found stored by a read-back, renewal
// issues a new cert rather than writing the held one again.
func TestOrchestrator_RenewalAfterARetriedWriteIssues(t *testing.T) {
	for _, landed := range []bool{false, true} {
		now := time.Now()
		clock := func() time.Time { return now }
		iss := &fakeIssuer{}
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
		iss.push(fakeScript{cert: makeCert(t, now.Add(180*24*time.Hour)), key: makeKey(t)})
		certs := &unwritableCerts{CertStore: NewMemCertStore(), setErr: errors.New("disk full")}
		var store CertStore = certs
		if landed {
			// The write lands but reports an error; the retry reads it back.
			store = &hookCerts{CertStore: NewMemCertStore(), setErr: errors.New("reload failed")}
		}
		o := newOrch(t, iss, store, newFakeStatus(), clock)
		req := Request{Namespace: "prod", Name: "api", Host: "api.example.com"}

		o.Submit(req)
		tick(o)
		certs.setErr = nil // the landed case's store fails only once anyway
		now = now.Add(time.Hour)
		tick(o)
		got, _ := o.Status(req)
		require.Equal(t, types.IngressCertIssued, got.State, "landed=%v", landed)
		require.EqualValues(t, 1, iss.calls.Load(), "landed=%v", landed)

		now = now.Add(89 * 24 * time.Hour) // past the renewal point
		tick(o)
		tick(o)
		assert.EqualValues(t, 2, iss.calls.Load(), "landed=%v: renewal wrote the held cert instead of issuing", landed)
	}
}

// A renewal whose write keeps failing, with the old cert still in the store,
// issues once: the old cert is due for renewal, so the read-back does not
// take it over the held new one.
func TestOrchestrator_AFailedRenewalWriteIssuesOnce(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	mem := NewMemCertStore()
	require.NoError(t, mem.Set(ctx, host, makeCert(t, now.Add(90*24*time.Hour)), makeKey(t)))
	renewed := makeCert(t, now.Add(180*24*time.Hour))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: renewed, key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(180*24*time.Hour)), key: makeKey(t)})
	certs := &unwritableCerts{CertStore: mem}
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	got, _ := o.Status(req)
	require.Equal(t, types.IngressCertIssued, got.State, "reused at submit")

	now = now.Add(61 * 24 * time.Hour) // past the renewal point
	certs.setErr = errors.New("disk full")
	for i := 0; i < 5; i++ {
		tick(o)
		now = now.Add(time.Hour)
	}
	assert.EqualValues(t, 1, iss.calls.Load(), "renewal issued again for a failed write")

	certs.setErr = nil
	tick(o)
	stored, _, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, renewed, stored)
}

// While the store cannot be read, a held cert is neither written nor
// replaced by a new issuance; once it can, the held cert is written.
func TestOrchestrator_AFailedReadKeepsTheHeldCert(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	issued := makeCert(t, now.Add(90*24*time.Hour))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: issued, key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	writes := &unwritableCerts{CertStore: NewMemCertStore(), setErr: errors.New("disk full")}
	certs := &flakyCerts{CertStore: writes}
	o := newOrch(t, iss, certs, newFakeStatus(), clock)

	o.Submit(Request{Namespace: "prod", Name: "api", Host: host})
	tick(o)
	require.Equal(t, 1, writes.sets)

	certs.failure = errBadgerVlog
	writes.setErr = nil
	for i := 0; i < 3; i++ {
		now = now.Add(time.Hour)
		tick(o)
	}
	assert.Equal(t, 1, writes.sets, "wrote without a successful read")
	assert.EqualValues(t, 1, iss.calls.Load())

	certs.failure = nil
	now = now.Add(time.Hour)
	tick(o)
	stored, _, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, issued, stored)
	assert.EqualValues(t, 1, iss.calls.Load())
}

// A held cert within the renewal floor of its expiry is not written: renewal
// could not come before it expired, so it would be served expired.
func TestOrchestrator_ANearlyExpiredUnstoredCertIsIssuedAgain(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	const host = "api.example.com"
	fresh := makeCert(t, now.Add(90*24*time.Hour))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(3*time.Hour)), key: makeKey(t)})
	iss.push(fakeScript{cert: fresh, key: makeKey(t)})
	certs := &unwritableCerts{CertStore: NewMemCertStore(), setErr: errors.New("disk full")}
	o := newOrch(t, iss, certs, newFakeStatus(), clock)

	o.Submit(Request{Namespace: "prod", Name: "api", Host: host})
	tick(o)
	require.EqualValues(t, 1, iss.calls.Load())

	certs.setErr = nil
	now = now.Add(150 * time.Minute) // 30 minutes left on the held cert
	tick(o)
	assert.EqualValues(t, 2, iss.calls.Load(), "wrote a cert that expires before it can be renewed")
	stored, _, err := certs.Get(ctx, host)
	require.NoError(t, err)
	assert.Equal(t, fresh, stored)
}

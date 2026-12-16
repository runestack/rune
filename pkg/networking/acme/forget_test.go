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

// hookIssuer runs during inside each issuance.
type hookIssuer struct {
	fakeIssuer
	during func()
}

func (i *hookIssuer) Issue(ctx context.Context, host string) ([]byte, []byte, error) {
	i.during()
	return i.fakeIssuer.Issue(ctx, host)
}

// The result of an issuance whose request was forgotten meanwhile is
// dropped: neither the cert nor a refusal reaches the store.
func TestOrchestrator_ForgetDropsAnIssuanceInProgress(t *testing.T) {
	now := time.Now()
	for name, result := range map[string]fakeScript{
		"good cert":    {cert: makeCert(t, now.Add(200*24*time.Hour)), key: makeKey(t)},
		"refused cert": {cert: garbageCert, key: makeKey(t)},
	} {
		for _, resubmit := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				certs := NewMemCertStore()
				other := makeCert(t, now.Add(90*24*time.Hour))
				req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
				iss := &hookIssuer{}
				iss.push(result)
				o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
				iss.during = func() {
					o.Forget(req)
					require.NoError(t, o.Replace(ctx, req.Host, other, makeKey(t)))
					if resubmit {
						o.Submit(req)
					}
				}
				o.Submit(req)
				tick(o)

				stored, _, err := certs.Get(ctx, req.Host)
				require.NoError(t, err)
				assert.Equal(t, other, stored)
				reason, err := certs.Rejection(ctx, req.Host)
				require.NoError(t, err)
				assert.Empty(t, reason)
				tick(o)
				assert.EqualValues(t, 1, iss.calls.Load())
			})
		}
	}
}

// A request forgotten while another one is issuing is not issued in the
// same tick.
func TestOrchestrator_ForgetStopsARequestDueInTheSameTick(t *testing.T) {
	now := time.Now()
	iss := &hookIssuer{}
	o := newOrch(t, iss, NewMemCertStore(), newFakeStatus(), func() time.Time { return now })
	a := Request{Namespace: "prod", Name: "a", Host: "a.example.com"}
	b := Request{Namespace: "prod", Name: "b", Host: "b.example.com"}
	iss.during = func() { o.Forget(a); o.Forget(b) }
	o.Submit(a)
	o.Submit(b)
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
}

// slowCerts blocks in Set until release is closed.
type slowCerts struct {
	CertStore
	entered, release chan struct{}
}

func (c *slowCerts) Set(ctx context.Context, host string, cert, key []byte) error {
	close(c.entered)
	<-c.release
	return c.CertStore.Set(ctx, host, cert, key)
}

// Forget waits for a write in progress, so a cert the caller stores next is
// not replaced by it.
func TestOrchestrator_ForgetWaitsForAWriteInProgress(t *testing.T) {
	now := time.Now()
	certs := &slowCerts{CertStore: NewMemCertStore(), entered: make(chan struct{}), release: make(chan struct{})}
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	o.Submit(req)
	ticked, forgot := make(chan struct{}), make(chan struct{})
	go func() { tick(o); close(ticked) }()
	<-certs.entered
	go func() { o.Forget(req); close(forgot) }()
	select {
	case <-forgot:
		t.Fatal("returned while a write was in progress")
	case <-time.After(50 * time.Millisecond):
	}
	close(certs.release)
	<-forgot
	<-ticked
}

// A host given another cert and then returned gets its ACME cert back without
// issuing, unless that one is due for renewal by then.
func TestOrchestrator_AReturnedHostGetsItsCertBack(t *testing.T) {
	for name, tc := range map[string]struct {
		away  time.Duration
		calls int64
	}{"still good": {time.Hour, 1}, "due": {65 * 24 * time.Hour, 2}} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			ctx := context.Background()
			certs := NewMemCertStore()
			iss := &fakeIssuer{}
			first := makeCert(t, now.Add(90*24*time.Hour))
			second := makeCert(t, now.Add(200*24*time.Hour))
			iss.push(fakeScript{cert: first, key: makeKey(t)})
			iss.push(fakeScript{cert: second, key: makeKey(t)})
			o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
			reqs := []Request{{Namespace: "prod", Name: "a", Host: "api.example.com"}, {Namespace: "prod", Name: "b", Host: "api.example.com"}}
			for _, r := range reqs {
				o.Submit(r)
			}
			tick(o)
			issuedOnce := iss.calls.Load()
			for _, r := range reqs {
				o.Forget(r)
			}
			require.NoError(t, o.Replace(ctx, reqs[0].Host, makeCert(t, now.Add(24*time.Hour)), makeKey(t)))
			now = now.Add(tc.away)
			o.Submit(reqs[0])
			tick(o)
			assert.Equal(t, issuedOnce+tc.calls-1, iss.calls.Load())
			got, _ := o.Status(reqs[0])
			assert.Equal(t, types.IngressCertIssued, got.State)
		})
	}
}

// Deleting a stored cert asks for a new one. The deleted one does not come
// back because another service on the host was forgotten, nor because it was
// brought back once before.
func TestOrchestrator_ADeletedCertIsNotBroughtBack(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	const host = "api.example.com"
	certs := NewMemCertStore()
	iss := &fakeIssuer{}
	for i := 0; i < 5; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+i)*24*time.Hour)), key: makeKey(t)})
	}
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	submit := func(name string) Request {
		r := Request{Namespace: "prod", Name: name, Host: host}
		o.Submit(r)
		tick(o)
		return r
	}
	a, b := submit("a"), submit("b")
	require.EqualValues(t, 1, iss.calls.Load())

	o.Forget(a) // b still has the host
	require.NoError(t, certs.Delete(ctx, host))
	c := submit("c")
	assert.EqualValues(t, 2, iss.calls.Load(), "with another service on the host")

	o.Forget(b)
	o.Forget(c)
	require.NoError(t, o.Replace(ctx, host, makeCert(t, now.Add(24*time.Hour)), makeKey(t)))
	submit("d")
	require.EqualValues(t, 2, iss.calls.Load(), "the cert issued earlier was not used")
	require.NoError(t, certs.Delete(ctx, host))
	submit("e")
	assert.EqualValues(t, 3, iss.calls.Load(), "after being used again")
}

// A cert whose issuance finished after its request was forgotten is kept for
// the next request rather than wasted.
func TestOrchestrator_ADroppedIssuanceIsUsedLater(t *testing.T) {
	now := time.Now()
	certs := NewMemCertStore()
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	iss := &hookIssuer{}
	cert := makeCert(t, now.Add(90*24*time.Hour))
	iss.push(fakeScript{cert: cert, key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	iss.during = func() { o.Forget(req) }
	o.Submit(req)
	tick(o)
	o.Submit(req)
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
	stored, _, err := certs.Get(context.Background(), req.Host)
	require.NoError(t, err)
	assert.Equal(t, cert, stored)
}

// A cert issued here comes back with its service, whatever was stored over
// it, unless the operator removed it at any point. Each letter is a step:
// (S)ubmit and tick, (F)orget, (R)eplace with a cert due for renewal or with
// a (L)asting one, and the operator (D)eleting the record, (E)mptying it or
// (O)verwriting it.
func TestOrchestrator_AnIssuedCertReturnsUnlessRemoved(t *testing.T) {
	for steps, calls := range map[string]int64{
		"SFS": 1, "SFRS": 1, "SFRRS": 1, "SFRSFRS": 1, "SFSFRS": 1, "SFLSFRS": 1, "SFES": 2,
		"SDFS": 2, "SFDS": 2, "SDFRS": 2, "SFDRS": 2, "SFRDS": 2, "SFRDRS": 2,
		"SFSDFRS": 2, "SFSFDRS": 2, "SFRSDFRS": 2, "SFRSFDS": 2,
		"SFOS": 2, "SOFRS": 2, "SFDRSFRS": 2,
	} {
		t.Run(steps, func(t *testing.T) {
			now := time.Now()
			ctx := context.Background()
			certs := &hookReads{CertStore: NewMemCertStore()}
			iss := &fakeIssuer{}
			for i := 0; i < 3; i++ {
				iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+i)*24*time.Hour)), key: makeKey(t)})
			}
			o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
			req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
			due, dueKey := makeCert(t, now.Add(24*time.Hour)), makeKey(t)
			for _, step := range steps {
				switch step {
				case 'S':
					o.Submit(req)
					tick(o)
					st, _ := o.Status(req)
					require.Equal(t, types.IngressCertIssued, st.State)
				case 'F':
					o.Forget(req)
				case 'R':
					require.NoError(t, o.Replace(ctx, req.Host, due, dueKey))
				case 'L':
					require.NoError(t, o.Replace(ctx, req.Host, makeCert(t, now.Add(80*24*time.Hour)), makeKey(t)))
				case 'D':
					require.NoError(t, certs.Delete(ctx, req.Host))
				case 'E':
					certs.err = ErrEmptyCertRecord
				case 'O':
					require.NoError(t, certs.Set(ctx, req.Host, due, dueKey))
				}
			}
			assert.Equal(t, calls, iss.calls.Load())
		})
	}
}

// landsLate fails writes after they land, while failing is set.
type landsLate struct {
	CertStore
	failing bool
}

func (c *landsLate) Set(ctx context.Context, host string, cert, key []byte) error {
	err := c.CertStore.Set(ctx, host, cert, key)
	if c.failing {
		return errors.New("connection lost")
	}
	return err
}

// The same holds for a cert whose write failed after landing, once it has
// been read back.
func TestOrchestrator_ADeletedCertStaysDeletedAfterAFailedWrite(t *testing.T) {
	now := time.Now()
	certs := &landsLate{CertStore: NewMemCertStore(), failing: true}
	iss := &fakeIssuer{}
	for i := 0; i < 2; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+i)*24*time.Hour)), key: makeKey(t)})
	}
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	o.Submit(req)
	tick(o)
	now = now.Add(time.Hour)
	tick(o)
	st, _ := o.Status(req)
	require.Equal(t, types.IngressCertIssued, st.State)
	certs.failing = false
	require.NoError(t, certs.Delete(context.Background(), req.Host))
	o.Forget(req)
	o.Submit(req)
	tick(o)
	assert.EqualValues(t, 2, iss.calls.Load())
}

// Nor when the write that failed was the one bringing it back.
func TestOrchestrator_ADeletedCertStaysDeletedAfterAFailedReturn(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	certs := &landsLate{CertStore: NewMemCertStore()}
	iss := &fakeIssuer{}
	for i := 0; i < 2; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+i)*24*time.Hour)), key: makeKey(t)})
	}
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	o.Submit(req)
	tick(o)
	o.Forget(req)
	require.NoError(t, o.Replace(ctx, req.Host, makeCert(t, now.Add(24*time.Hour)), makeKey(t)))
	certs.failing = true
	o.Submit(req)
	tick(o)
	certs.failing = false
	require.NoError(t, certs.Delete(ctx, req.Host))
	o.Forget(req)
	o.Submit(req)
	tick(o)
	assert.EqualValues(t, 2, iss.calls.Load())
}

// When the store cannot be read as a cert is replaced, whether the operator
// had removed it is not known, so it does not come back.
func TestOrchestrator_ACertReplacedUnreadDoesNotComeBack(t *testing.T) {
	now := time.Now()
	certs := &hookReads{CertStore: NewMemCertStore()}
	iss := &fakeIssuer{}
	for i := 0; i < 2; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+i)*24*time.Hour)), key: makeKey(t)})
	}
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	o.Submit(req)
	tick(o)
	o.Forget(req)
	certs.err = errors.New("cannot decrypt")
	require.NoError(t, o.Replace(context.Background(), req.Host, makeCert(t, now.Add(24*time.Hour)), makeKey(t)))
	certs.err = nil
	o.Submit(req)
	tick(o)
	assert.EqualValues(t, 2, iss.calls.Load())
}

// hookReads runs onGet before each read, and fails reads with err.
type hookReads struct {
	CertStore
	onGet func()
	err   error
}

func (c *hookReads) Get(ctx context.Context, host string) ([]byte, []byte, error) {
	if c.onGet != nil {
		c.onGet()
	}
	if c.err != nil {
		return nil, nil, c.err
	}
	return c.CertStore.Get(ctx, host)
}

// A request forgotten while the store is read before issuing is not issued.
func TestOrchestrator_ForgetDuringTheReadStopsTheIssuance(t *testing.T) {
	now := time.Now()
	certs := &hookReads{CertStore: NewMemCertStore()}
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	o.Submit(req)
	certs.onGet = func() { o.Forget(req) }
	tick(o)
	assert.Zero(t, iss.calls.Load())
}

// A host that changes hands while its own cert is being read back still gets
// that cert back later.
func TestOrchestrator_ReplaceDuringAReadKeepsTheCert(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	certs := &hookReads{CertStore: NewMemCertStore()}
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	o.Submit(req)
	tick(o)
	o.Forget(req)
	o.afterSubmitRead = func() {
		o.afterSubmitRead = nil
		o.Forget(req)
		require.NoError(t, o.Replace(ctx, req.Host, makeCert(t, now.Add(24*time.Hour)), makeKey(t)))
	}
	o.Submit(req)
	o.Submit(req)
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
}

// A stored cert that is not valid yet is replaced, but not over a clock
// that is a little behind.
func TestOrchestrator_AStoredCertNotValidYetIsReplaced(t *testing.T) {
	for behind, calls := range map[time.Duration]int64{2 * time.Hour: 0, 48 * time.Hour: 1} {
		t.Run(behind.String(), func(t *testing.T) {
			now := time.Now()
			certs := NewMemCertStore()
			req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
			stored := makeCert(t, now.Add(90*24*time.Hour))
			leaf, err := parseFirstCert(stored)
			require.NoError(t, err)
			require.NoError(t, certs.Set(context.Background(), req.Host, stored, makeKey(t)))
			now = leaf.NotBefore.Add(-behind)
			iss := &fakeIssuer{}
			iss.push(fakeScript{cert: stored, key: makeKey(t)})
			o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
			o.Submit(req)
			tick(o)
			assert.Equal(t, calls, iss.calls.Load())
		})
	}
}

// An issued cert for another host is refused rather than stored: reading it
// back, each restart would issue again.
func TestOrchestrator_AnIssuedCertForAnotherHostIsRefused(t *testing.T) {
	now := time.Now()
	iss := &fakeIssuer{}
	for i := 0; i < 5; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	}
	certs := NewMemCertStore()
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.net"}
	runRestarts(t, 3, iss, certs, req, &now)
	assert.EqualValues(t, 1, iss.calls.Load())
	reason, err := certs.Rejection(context.Background(), req.Host)
	require.NoError(t, err)
	assert.Contains(t, reason, "api.example.net")
}

// Issued certs are not remembered past the point of using them again.
func TestOrchestrator_OldCertsAreNotRemembered(t *testing.T) {
	now := time.Now()
	iss := &fakeIssuer{}
	o := newOrch(t, iss, NewMemCertStore(), newFakeStatus(), func() time.Time { return now })
	for _, host := range []string{"a.example.com", "b.example.com"} {
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
		req := Request{Namespace: "prod", Name: "web", Host: host}
		o.Submit(req)
		tick(o)
		o.Forget(req)
		require.Len(t, o.issued, 1, host)
		now = now.Add(61 * 24 * time.Hour)
	}
}

// A cert for another host does not lift a refusal not recorded yet.
func TestOrchestrator_ACertForAnotherHostDoesNotLiftAPendingRefusal(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	mem := NewMemCertStore()
	certs := &unrecordableCerts{CertStore: mem, failing: true}
	iss := garbageIssuer(t, 3)
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.net"}
	o.Submit(req)
	tick(o)
	require.NoError(t, mem.Set(ctx, req.Host, makeCert(t, now.Add(90*24*time.Hour)), makeKey(t)))
	now = now.Add(time.Minute)
	settle(o, &now)
	assert.EqualValues(t, 1, iss.calls.Load())
}

// failingSet fails writes without storing anything, while failing is set.
// duringSet, when set, runs in each write.
type failingSet struct {
	CertStore
	failing   bool
	duringSet func()
}

func (c *failingSet) Set(ctx context.Context, host string, cert, key []byte) error {
	if c.duringSet != nil {
		c.duringSet()
	}
	if c.failing {
		return errors.New("disk full")
	}
	return c.CertStore.Set(ctx, host, cert, key)
}

// A cert the operator overwrote does not come back because storing another
// over it had failed before.
func TestOrchestrator_AFailedReplaceDoesNotHideAnOverwrite(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	certs := &failingSet{CertStore: NewMemCertStore()}
	iss := &fakeIssuer{}
	for i := 0; i < 2; i++ {
		iss.push(fakeScript{cert: makeCert(t, now.Add(time.Duration(90+i)*24*time.Hour)), key: makeKey(t)})
	}
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
	due, dueKey := makeCert(t, now.Add(24*time.Hour)), makeKey(t)
	o.Submit(req)
	tick(o)
	o.Forget(req)
	certs.failing = true
	require.Error(t, o.Replace(ctx, req.Host, due, dueKey))
	certs.failing = false
	require.NoError(t, certs.Set(ctx, req.Host, due, dueKey))
	o.Submit(req)
	tick(o)
	assert.EqualValues(t, 2, iss.calls.Load())
}

// An issuance that finishes while another cert is being stored is kept for
// later, over the older one.
func TestOrchestrator_AnIssuanceFinishingDuringReplaceIsKept(t *testing.T) {
	for _, removed := range []bool{false, true} {
		now := time.Now()
		ctx := context.Background()
		certs := &failingSet{CertStore: NewMemCertStore()}
		iss := &hookIssuer{during: func() {}}
		iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
		iss.push(fakeScript{cert: makeCert(t, now.Add(150*24*time.Hour)), key: makeKey(t)})
		o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
		req := Request{Namespace: "prod", Name: "web", Host: "api.example.com"}
		o.Submit(req)
		tick(o)
		now = now.Add(65 * 24 * time.Hour) // due, so the next ticks renew
		if removed {
			require.NoError(t, certs.Delete(ctx, req.Host))
		}

		issuing, finish, ticked := make(chan struct{}), make(chan struct{}), make(chan struct{})
		iss.during = func() { close(issuing); <-finish }
		go func() { tick(o); tick(o); close(ticked) }()
		<-issuing
		o.Forget(req)
		certs.duringSet = func() { certs.duringSet = nil; close(finish); <-ticked }
		require.NoError(t, o.Replace(ctx, req.Host, makeCert(t, now.Add(24*time.Hour)), makeKey(t)))

		iss.during = func() {}
		o.Submit(req)
		tick(o)
		assert.EqualValues(t, 2, iss.calls.Load(), "removed=%v", removed)
		st, _ := o.Status(req)
		assert.Equal(t, types.IngressCertIssued, st.State)
	}
}

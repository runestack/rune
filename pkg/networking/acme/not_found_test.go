package acme

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errBadgerVlog is how Badger words a missing value-log file.
var errBadgerVlog = errors.New("file with ID: 3 not found")

// failingStore fails secret reads and deletes with failure while it is set.
type failingStore struct {
	*store.MemoryStore
	failure error
}

func (s *failingStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, v interface{}) error {
	if s.failure != nil {
		return s.failure
	}
	return s.MemoryStore.Get(ctx, rt, ns, name, v)
}

func (s *failingStore) Delete(ctx context.Context, rt types.ResourceType, ns, name string) error {
	if s.failure != nil {
		return s.failure
	}
	return s.MemoryStore.Delete(ctx, rt, ns, name)
}

func newFailingCertStore(t *testing.T) (*BadgerCertStore, *failingStore) {
	t.Helper()
	ms := store.NewMemoryStore()
	require.NoError(t, ms.Open(""))
	t.Cleanup(func() { _ = ms.Close() })
	st := &failingStore{MemoryStore: ms}
	return NewBadgerCertStore(st, repos.WithKEKBytes(testKEK)), st
}

// A corrupt read is not a missing cert. Read as "no cert", the orchestrator
// issues a fresh one, and repeated restarts spend the ACME rate limit.
func TestBadgerCertStore_ACorruptReadIsAnError(t *testing.T) {
	ctx := context.Background()
	certs, st := newFailingCertStore(t)
	require.NoError(t, certs.Set(ctx, "api.example.com", []byte("cert"), []byte("key")))

	st.failure = errBadgerVlog
	_, _, err := certs.Get(ctx, "api.example.com")
	assert.ErrorIs(t, err, errBadgerVlog, "get")
	assert.ErrorIs(t, certs.Set(ctx, "api.example.com", []byte("new"), []byte("new")), errBadgerVlog, "set")
	assert.ErrorIs(t, certs.Delete(ctx, "api.example.com"), errBadgerVlog, "delete")

	st.failure = nil
	got, _, err := certs.Get(ctx, "api.example.com")
	require.NoError(t, err)
	assert.Equal(t, "cert", string(got), "the failed set wrote nothing")
}

// flakyCerts fails Get while failure is set.
type flakyCerts struct {
	CertStore
	failure error
}

func (c *flakyCerts) Get(ctx context.Context, host string) ([]byte, []byte, error) {
	if c.failure != nil {
		return nil, nil, c.failure
	}
	return c.CertStore.Get(ctx, host)
}

// The orchestrator issues only after a store read succeeds. While the store
// cannot be read, issuance waits with backoff; once it can, a live cert is
// reused rather than issued again.
func TestOrchestrator_DoesNotIssueWhileTheStoreCannotBeRead(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	ctx := context.Background()
	host := "api.example.com"
	live := makeCert(t, now.Add(60*24*time.Hour))

	mem := NewMemCertStore()
	require.NoError(t, mem.Set(ctx, host, live, makeKey(t)))
	certs := &flakyCerts{CertStore: mem, failure: errBadgerVlog}
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: host}

	o.Submit(req)
	tick(o)
	assert.Zero(t, iss.calls.Load(), "issued while the store could not be read")
	got, _ := o.Status(req)
	assert.Equal(t, types.IngressCertFailed, got.State)
	assert.Contains(t, got.LastError, errBadgerVlog.Error())

	certs.failure = nil
	now = now.Add(time.Minute)
	tick(o)
	assert.Zero(t, iss.calls.Load(), "issued over a live cert")
	got, _ = o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
}

// With the store readable again and no cert in it, issuance goes ahead.
func TestOrchestrator_IssuesOnceTheStoreReadsEmpty(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	certs := &flakyCerts{CertStore: NewMemCertStore(), failure: errBadgerVlog}
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: "api.example.com"}

	o.Submit(req)
	certs.failure = nil
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load())
	got, _ := o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
}

// hookCerts runs onGet inside the first Get and fails Set once with setErr
// after the write has landed.
type hookCerts struct {
	CertStore
	onGet  func()
	getErr error
	setErr error
}

func (c *hookCerts) Get(ctx context.Context, host string) ([]byte, []byte, error) {
	if f := c.onGet; f != nil {
		c.onGet = nil
		f()
	}
	if c.getErr != nil {
		return nil, nil, c.getErr
	}
	return c.CertStore.Get(ctx, host)
}

func (c *hookCerts) Set(ctx context.Context, host string, cert, key []byte) error {
	if err := c.CertStore.Set(ctx, host, cert, key); err != nil {
		return err
	}
	err := c.setErr
	c.setErr = nil
	return err
}

// Submit reads the store outside the mutex, and a tick that runs meanwhile
// must not issue on the strength of a read that has not finished.
func TestOrchestrator_ATickDuringSubmitsReadDoesNotIssue(t *testing.T) {
	now := time.Now()
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	certs := &hookCerts{CertStore: NewMemCertStore(), getErr: errBadgerVlog}
	o := newOrch(t, iss, certs, newFakeStatus(), func() time.Time { return now })
	certs.onGet = func() { tick(o) }

	o.Submit(Request{Namespace: "prod", Name: "api", Host: "api.example.com"})
	assert.Zero(t, iss.calls.Load())
}

// A write that landed but reported an error is read back before issuing
// again, so the retry reuses the stored cert.
func TestOrchestrator_AFailedWriteIsReadBackBeforeIssuingAgain(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	certs := &hookCerts{CertStore: NewMemCertStore(), setErr: errBadgerVlog}
	o := newOrch(t, iss, certs, newFakeStatus(), clock)
	req := Request{Namespace: "prod", Name: "api", Host: "api.example.com"}

	o.Submit(req)
	tick(o)
	require.EqualValues(t, 1, iss.calls.Load())
	got, _ := o.Status(req)
	require.Equal(t, types.IngressCertFailed, got.State)

	now = now.Add(time.Minute)
	tick(o)
	assert.EqualValues(t, 1, iss.calls.Load(), "issued again over a stored cert")
	got, _ = o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
}

// A tick between Submit's successful read and its use of it must not issue:
// the request is still unprobed until reuse records the read and, for a live
// cert, Issued, together.
func TestOrchestrator_ATickBetweenSubmitsReadAndReuseDoesNotIssue(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	const host = "api.example.com"
	mem := NewMemCertStore()
	require.NoError(t, mem.Set(ctx, host, makeCert(t, now.Add(60*24*time.Hour)), makeKey(t)))
	iss := &fakeIssuer{}
	iss.push(fakeScript{cert: makeCert(t, now.Add(90*24*time.Hour)), key: makeKey(t)})
	o := newOrch(t, iss, mem, newFakeStatus(), func() time.Time { return now })
	o.afterSubmitRead = func() { tick(o) }

	req := Request{Namespace: "prod", Name: "api", Host: host}
	o.Submit(req)
	assert.Zero(t, iss.calls.Load(), "issued over a live cert")
	got, _ := o.Status(req)
	assert.Equal(t, types.IngressCertIssued, got.State)
}

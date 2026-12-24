package releasectl

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// next receives from ch, and fails the test instead of hanging.
func next[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(20 * time.Second):
		t.Fatal("nothing came for 20 seconds")
	}
	return v
}

// cancelWithin is Cancel, and gives up instead of hanging.
func cancelWithin(ctx context.Context, c *Controller, revision int) (*Cancelled, error) {
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	return c.Cancel(ctx, "default", "app", revision)
}

// startCast runs a cast of webRelease until it hangs in the create of its service.
func startCast(ctx context.Context, t *testing.T, c *Controller, o *blockingOrch, change func(*release.ReleaseSpec, *Payloads)) chan error {
	spec, p := webRelease(false)
	if change != nil {
		change(&spec, &p)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Cast(ctx, spec, p)
		done <- err
	}()
	next(t, o.entered)
	return done
}

func releaseStatus(t *testing.T, c *Controller) types.ReleaseStatus {
	t.Helper()
	rel, err := c.releases.GetByName(context.Background(), "default", "app")
	require.NoError(t, err)
	return rel.Status
}

func TestCancel_StopsACast(t *testing.T) {
	for _, detach := range []bool{true, false} {
		c, o := newBlockingController(t, true)
		ctx := context.Background()
		var done chan error
		if detach {
			spec, p := webRelease(true)
			_, _, err := c.Cast(ctx, spec, p)
			require.NoError(t, err)
			next(t, o.entered)
		} else {
			done = startCast(ctx, t, c, o, nil)
		}

		got, err := cancelWithin(ctx, c, 0)
		require.NoError(t, err)
		require.Equal(t, &Cancelled{Revision: 1}, got)
		require.Equal(t, types.ReleaseStatusFailed, releaseStatus(t, c), "recorded before cancel returns")
		if !detach {
			require.EqualError(t, next(t, done), "cancelled by `rune release cancel`")
		}
		require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{}), "the release is free again")
	}
}

// A service that never gets ready is what cancel is for.
func TestCancel_StopsTheWaitForReadiness(t *testing.T) {
	c, _ := newBlockingController(t, true)
	o := &neverReady{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), asked: make(chan struct{})}
	c.orch, c.verifyTimeout = o, time.Hour
	spec, p := webRelease(true)
	_, _, err := c.Cast(context.Background(), spec, p)
	require.NoError(t, err)
	next(t, o.asked)
	_, err = cancelWithin(context.Background(), c, 0)
	require.NoError(t, err)
	require.Equal(t, types.ReleaseStatusFailed, releaseStatus(t, c))
	_, err = c.orch.GetService(context.Background(), "default", "web")
	require.NoError(t, err, "what was applied stays")
}

type neverReady struct {
	*orchestrator.FakeOrchestrator
	asked chan struct{}
	once  sync.Once
}

func (o *neverReady) GetServiceStatus(context.Context, string, string) (*types.ServiceStatusInfo, error) {
	o.once.Do(func() { close(o.asked) })
	return &types.ServiceStatusInfo{Status: types.ServiceStatusPending, DesiredInstances: 1}, nil
}

// slowRollback holds the rollback of a cast at the deletion of its service.
type slowRollback struct {
	*neverReady
	deleting, goOn chan struct{}
}

func (o *slowRollback) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	close(o.deleting)
	<-o.goOn
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return o.FakeOrchestrator.DeleteService(ctx, req)
}

func TestCancel_WaitsForTheRollbackAndCannotStopIt(t *testing.T) {
	for _, giveUp := range []bool{false, true} {
		c, _ := newBlockingController(t, true)
		o := &slowRollback{
			neverReady: &neverReady{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), asked: make(chan struct{})},
			deleting:   make(chan struct{}), goOn: make(chan struct{}),
		}
		c.orch, c.verifyTimeout = o, time.Hour
		spec, p := webRelease(true)
		spec.Atomic = true
		_, _, err := c.Cast(context.Background(), spec, p)
		require.NoError(t, err)
		next(t, o.asked)

		ctx, stop := context.WithCancel(context.Background())
		type result struct {
			got *Cancelled
			err error
		}
		done := make(chan result, 1)
		go func() {
			got, err := cancelWithin(ctx, c, 0)
			done <- result{got, err}
		}()
		next(t, o.deleting)
		if giveUp {
			stop()
			require.ErrorIs(t, next(t, done).err, context.Canceled)
		} else {
			select {
			case <-done:
				t.Fatal("did not wait for the rollback")
			case <-time.After(100 * time.Millisecond):
			}
		}
		close(o.goOn)
		if !giveUp {
			res := next(t, done)
			require.NoError(t, res.err)
			require.Equal(t, &Cancelled{Revision: 1, RolledBack: true}, res.got)
		}
		require.Eventually(t, func() bool {
			svc, err := o.GetService(context.Background(), "default", "web")
			return (err != nil || beingDeleted(svc)) && releaseStatus(t, c) == types.ReleaseStatusFailed
		}, 5*time.Second, 10*time.Millisecond, "the rollback goes on")
		stop()
	}
}

func TestCancel_SaysWhyThereIsNothingToCancel(t *testing.T) {
	c, o := newBlockingController(t, true)
	ctx := context.Background()
	refused := func(revision int, want string) {
		t.Helper()
		_, err := cancelWithin(ctx, c, revision)
		require.ErrorIs(t, err, ErrNotCancelled)
		require.EqualError(t, err, want)
	}
	refused(0, "no cast of default/app is in progress")

	_, unlock, err := c.locks.acquire("default", "app", opUninstall, time.Hour)
	require.NoError(t, err)
	refused(0, "an uninstall of default/app is in progress, and that can't be cancelled")
	unlock()

	done := startCast(ctx, t, c, o, nil)
	refused(7, "revision 7 of default/app is not in progress, revision 1 is")
	close(o.release)
	require.NoError(t, next(t, done), "the cast went on")
	refused(1, "no cast of default/app is in progress")
}

// hookAuth allows everything, and runs hook at the first question.
type hookAuth struct{ hook func() }

func (a *hookAuth) Authorize(context.Context, string, string, string, string) (bool, error) {
	if h := a.hook; h != nil {
		a.hook = nil
		h()
	}
	return true, nil
}

// While the permissions are checked, the cast ends and the next one starts.
func TestCancel_NeverHitsTheNextCast(t *testing.T) {
	c, o := newBlockingController(t, true)
	auth := &hookAuth{}
	c.SetAdmission(authz.NewGate(auth))
	ctx := authctx.WithSubject(context.Background(), "ci")
	first := startCast(ctx, t, c, o, nil)

	later := &blockingOrch{FakeOrchestrator: o.FakeOrchestrator, entered: make(chan struct{}), release: make(chan struct{}), honorCtx: true}
	var second chan error
	auth.hook = func() {
		close(o.release)
		require.NoError(t, next(t, first))
		c.orch = later
		second = startCast(ctx, t, c, later, func(spec *release.ReleaseSpec, p *Payloads) {
			ref := svcRef("default", "other")
			spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
			p.Services[ref.Key()] = &types.Service{Name: "other", Namespace: "default", Image: "nginx", Scale: 1}
		})
	}
	_, err := cancelWithin(ctx, c, 0)
	require.EqualError(t, err, "revision 1 of default/app was deployed before it could be cancelled")
	select {
	case err := <-second:
		t.Fatalf("the next cast ended too: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(later.release)
	require.NoError(t, next(t, second))
	require.Equal(t, types.ReleaseStatusDeployed, releaseStatus(t, c))
}

type authFunc func(sub, resource, ns string) bool

func (f authFunc) Authorize(_ context.Context, sub, resource, _, ns string) (bool, error) {
	return f(sub, resource, ns), nil
}

func TestCancel_NeedsThePermissionsOfTheCast(t *testing.T) {
	for name, may := range map[string]authFunc{
		"another namespace it writes to": func(_, _, ns string) bool { return ns != "billing" },
		"a kind it writes":               func(_, resource, _ string) bool { return resource != "configmaps" },
	} {
		t.Run(name, func(t *testing.T) {
			c, o := newBlockingController(t, true)
			c.SetAdmission(authz.NewGate(authFunc(func(sub, resource, ns string) bool {
				return sub == "deployer" || may(sub, resource, ns)
			})))
			done := startCast(authctx.WithSubject(context.Background(), "deployer"), t, c, o, func(spec *release.ReleaseSpec, p *Payloads) {
				ref := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "billing", Name: "rates"}
				spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
				p.Configmaps = map[string]*types.Configmap{ref.Key(): {Name: "rates", Namespace: "billing", Data: map[string]string{"k": "v"}}}
			})
			_, err := cancelWithin(authctx.WithSubject(context.Background(), "ci"), c, 0)
			require.ErrorIs(t, err, ErrCancelDenied)
			require.NotContains(t, err.Error(), "billing")
			close(o.release)
			require.NoError(t, next(t, done), "the cast went on")
		})
	}
}

func TestCancel_NeedsTheVerbForWhatTheServiceIsAllowed(t *testing.T) {
	c, o := newBlockingController(t, true)
	c.SetAdmission(authz.NewGate(allowAll{}))
	done := startCast(authctx.WithSubject(context.Background(), "admin"), t, c, o, func(spec *release.ReleaseSpec, p *Payloads) {
		*spec, *p = privSpec(false)
	})
	c.SetAdmission(authz.NewGate(castScoped{}))
	_, err := cancelWithin(authctx.WithSubject(context.Background(), "ci"), c, 0)
	require.ErrorIs(t, err, ErrCancelDenied)
	close(o.release)
	require.NoError(t, next(t, done))
}

func TestCancel_StopsACastThatWaitsForSpace(t *testing.T) {
	for _, atomicCast := range []bool{false, true} {
		var free atomic.Uint64
		free.Store(100)
		c := NewController(orchestrator.NewFakeOrchestrator(), store.OpenTestBadgerStore(t, &free), log.NewTestLogger())
		spec, p := webRelease(false)
		spec.Atomic = atomicCast
		done := make(chan error, 1)
		go func() {
			_, _, err := c.Cast(context.Background(), spec, p)
			done <- err
		}()
		require.Eventually(t, func() bool { return c.locks.current("default", "app") != nil }, 5*time.Second, time.Millisecond)
		got, err := cancelWithin(context.Background(), c, 0)
		require.NoError(t, err)
		require.Equal(t, &Cancelled{Revision: 1, Unrecorded: true}, got)
		require.EqualError(t, next(t, done), "cancelled by `rune release cancel`")
	}
}

// brokenCreate fails to create a service once it is let go.
type brokenCreate struct{ *blockingOrch }

func (o brokenCreate) CreateService(ctx context.Context, svc *types.Service) error {
	if err := o.blockingOrch.CreateService(ctx, svc); err != nil {
		return err
	}
	return errors.New("no luck")
}

// The failed record can't be written, and must not hold the release.
func TestCancel_FreesTheReleaseOnAFullDisk(t *testing.T) {
	for _, failsFirst := range []bool{false, true} {
		var free atomic.Uint64
		free.Store(2000)
		o := &blockingOrch{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), entered: make(chan struct{}), release: make(chan struct{}), honorCtx: true}
		c := NewController(brokenCreate{o}, store.OpenTestBadgerStore(t, &free), log.NewTestLogger())
		done := startCast(context.Background(), t, c, o, nil)
		free.Store(100)
		if failsFirst {
			close(o.release)
			select {
			case err := <-done:
				t.Fatalf("did not wait for space: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
		}

		_, err := cancelWithin(context.Background(), c, 0)
		if failsFirst {
			require.EqualError(t, err, "revision 1 of default/app failed before it could be cancelled: no luck")
		} else {
			require.NoError(t, err)
		}
		require.Error(t, next(t, done))
		require.Nil(t, c.locks.current("default", "app"))
		require.Equal(t, types.ReleaseStatusPending, releaseStatus(t, c))

		free.Store(2000)
		require.Eventually(t, func() bool { return releaseStatus(t, c) == types.ReleaseStatusFailed }, 10*time.Second, 20*time.Millisecond)
	}
}

// spaceRollback needs disk space to delete a service, as the real one does.
type spaceRollback struct {
	*neverReady
	guard *store.DiskGuard
}

func (o spaceRollback) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	if err := o.guard.AwaitWrite(ctx); err != nil {
		return nil, err
	}
	return o.FakeOrchestrator.DeleteService(ctx, req)
}

func TestCancel_SaysThatTheRollbackWaitsForSpace(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	o := spaceRollback{&neverReady{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), asked: make(chan struct{})}, st.Disk()}
	c := NewController(o, st, log.NewTestLogger())
	spec, p := webRelease(true)
	spec.Atomic = true
	_, _, err := c.Cast(context.Background(), spec, p)
	require.NoError(t, err)
	next(t, o.asked)
	free.Store(100)

	_, err = cancelWithin(context.Background(), c, 0)
	require.ErrorIs(t, err, ErrStillStopping)
	require.Regexp(t, `^revision 1 of default/app is cancelled, but its rollback waits for disk space\. `+
		`If there is enough within 21m\d+s, it finishes by itself: not enough disk space: 100 MB free`, err.Error())
	hold := c.locks.current("default", "app")
	require.NotNil(t, hold, "nothing else may touch the release meanwhile")

	free.Store(2000)
	next(t, hold.done)
	require.NotErrorIs(t, hold.err, release.ErrRollbackIncomplete)
	require.Equal(t, types.ReleaseStatusFailed, releaseStatus(t, c))
}

// Only a rollback on a full disk is worth more than waiting.
func TestCancel_WaitsForASlowStep(t *testing.T) {
	for _, tc := range []struct {
		atomic bool
		free   uint64
	}{{false, 100}, {true, 2000}} {
		var free atomic.Uint64
		free.Store(2000)
		o := &blockingOrch{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), entered: make(chan struct{}), release: make(chan struct{})}
		c := NewController(o, store.OpenTestBadgerStore(t, &free), log.NewTestLogger())
		done := startCast(context.Background(), t, c, o, func(spec *release.ReleaseSpec, _ *Payloads) { spec.Atomic = tc.atomic })
		free.Store(tc.free)
		ctx, stop := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, err := c.Cancel(ctx, "default", "app", 0)
		stop()
		require.NotErrorIs(t, err, ErrStillStopping)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		close(o.release)
		next(t, done)
	}
}

func TestCancel_SaysThatTheCastIsDeployedButNotRecorded(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	c := NewController(orchestrator.NewFakeOrchestrator(), store.OpenTestBadgerStore(t, &free), log.NewTestLogger())
	hold, unlock, err := c.locks.acquire("default", "app", opCast, time.Hour)
	require.NoError(t, err)
	c.locks.setRevision(hold, 1)
	hold.allowCancel(false, func(context.Context) error { return nil })
	recs := &records{repo: c.releases, cancelled: hold.ctx.Done()}
	rel := &types.Release{Name: "app", Namespace: "default", Revision: 1, Operation: "op", Status: types.ReleaseStatusPending}
	require.NoError(t, recs.Save(context.Background(), rel, 0))
	free.Store(100)
	go func() {
		rel.Status = types.ReleaseStatusDeployed
		hold.err = recs.Save(context.Background(), rel, 1)
		unlock()
	}()

	_, err = cancelWithin(context.Background(), c, 0)
	require.ErrorIs(t, err, ErrNotCancelled)
	require.EqualError(t, err, "revision 1 of default/app was deployed before it could be cancelled. "+
		"The server's disk is full, so the release shows as pending until there is space again")
	free.Store(2000)
	require.Eventually(t, func() bool { return releaseStatus(t, c) == types.ReleaseStatusDeployed }, 10*time.Second, 20*time.Millisecond)
}

func TestCancel_GivesUpOnACastThatIsStillChecked(t *testing.T) {
	c, _ := newBlockingController(t, true)
	c.admitWait = 10 * time.Millisecond
	hold, unlock, err := c.locks.acquire("default", "app", opCast, time.Hour)
	require.NoError(t, err)
	defer unlock()
	_, err = cancelWithin(context.Background(), c, 0)
	require.ErrorIs(t, err, ErrNotCancelled)
	require.EqualError(t, err, "not cancelled: the cast of default/app is still being checked, and has changed nothing yet. Try again in a moment")
	require.NoError(t, hold.ctx.Err(), "the cast goes on")
}

func TestReleaseHold_AllowsCancelOnce(t *testing.T) {
	var locks releaseLocks
	hold, unlock, err := locks.acquire("default", "app", opCast, time.Hour)
	require.NoError(t, err)
	defer unlock()
	hold.allowCancel(true, nil)
	hold.allowCancel(false, nil)
	require.True(t, hold.atomic)
}

// The cast would stop keeping a volume, which takes a right of its own.
func TestCancel_NeedsTheRightToStopKeepingAVolume(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
	require.NoError(t, err)
	o := &blockingOrch{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), entered: make(chan struct{}), release: make(chan struct{}), honorCtx: true}
	f.c.orch = o
	f.c.SetAdmission(authz.NewGate(authFunc(func(sub, resource, _ string) bool { return sub == "deployer" || resource != "volumes" })))
	f.ctx = authctx.WithSubject(f.ctx, "deployer")
	done := make(chan error, 1)
	go func() {
		_, err := f.cast("app", nil, f.service("db", 1))
		done <- err
	}()
	next(t, o.entered)
	_, err = cancelWithin(authctx.WithSubject(context.Background(), "ci"), f.c, 0)
	require.ErrorIs(t, err, ErrCancelDenied)
	close(o.release)
	require.NoError(t, next(t, done))
}

type failingRollback struct{ *neverReady }

func (failingRollback) DeleteService(context.Context, *types.DeletionRequest) (*types.DeletionResponse, error) {
	return nil, errors.New("no luck")
}

func TestCancel_SaysIfTheRollbackIsIncomplete(t *testing.T) {
	c, _ := newBlockingController(t, true)
	o := failingRollback{&neverReady{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), asked: make(chan struct{})}}
	c.orch, c.verifyTimeout = o, time.Hour
	spec, p := webRelease(true)
	spec.Atomic = true
	_, _, err := c.Cast(context.Background(), spec, p)
	require.NoError(t, err)
	next(t, o.asked)
	_, err = cancelWithin(context.Background(), c, 0)
	require.ErrorIs(t, err, release.ErrRollbackIncomplete)
	require.ErrorContains(t, err, "no luck")
}

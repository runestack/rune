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

// startCast runs a cast of webRelease until it hangs in the create of its service.
func startCast(ctx context.Context, c *Controller, o *blockingOrch, change func(*release.ReleaseSpec, *Payloads)) chan error {
	spec, p := webRelease(false)
	if change != nil {
		change(&spec, &p)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Cast(ctx, spec, p)
		done <- err
	}()
	<-o.entered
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
			<-o.entered
		} else {
			done = startCast(ctx, c, o, nil)
		}

		got, err := c.Cancel(ctx, "default", "app", 0)
		require.NoError(t, err)
		require.Equal(t, &Cancelled{Revision: 1}, got)
		require.Equal(t, types.ReleaseStatusFailed, releaseStatus(t, c), "recorded before cancel returns")
		if !detach {
			require.EqualError(t, <-done, "cancelled by `rune release cancel`")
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
	<-o.asked
	_, err = c.Cancel(context.Background(), "default", "app", 0)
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
		<-o.asked

		ctx, stop := context.WithCancel(context.Background())
		type result struct {
			got *Cancelled
			err error
		}
		done := make(chan result, 1)
		go func() {
			got, err := c.Cancel(ctx, "default", "app", 0)
			done <- result{got, err}
		}()
		<-o.deleting
		if giveUp {
			stop()
			require.ErrorIs(t, (<-done).err, context.Canceled)
		} else {
			select {
			case <-done:
				t.Fatal("did not wait for the rollback")
			case <-time.After(100 * time.Millisecond):
			}
		}
		close(o.goOn)
		if !giveUp {
			res := <-done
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
		_, err := c.Cancel(ctx, "default", "app", revision)
		require.ErrorIs(t, err, ErrNotCancelled)
		require.EqualError(t, err, want)
	}
	refused(0, "no cast of default/app is in progress")

	_, unlock, err := c.locks.acquire("default", "app", opUninstall, time.Hour)
	require.NoError(t, err)
	refused(0, "an uninstall of default/app is in progress, and that can't be cancelled")
	unlock()

	done := startCast(ctx, c, o, nil)
	refused(7, "revision 7 of default/app is not in progress, revision 1 is")
	close(o.release)
	require.NoError(t, <-done, "the cast went on")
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
	first := startCast(ctx, c, o, nil)

	next := &blockingOrch{FakeOrchestrator: o.FakeOrchestrator, entered: make(chan struct{}), release: make(chan struct{}), honorCtx: true}
	var second chan error
	auth.hook = func() {
		close(o.release)
		require.NoError(t, <-first)
		c.orch = next
		second = startCast(ctx, c, next, func(spec *release.ReleaseSpec, p *Payloads) {
			ref := svcRef("default", "other")
			spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
			p.Services[ref.Key()] = &types.Service{Name: "other", Namespace: "default", Image: "nginx", Scale: 1}
		})
	}
	_, err := c.Cancel(ctx, "default", "app", 0)
	require.EqualError(t, err, "revision 1 of default/app was deployed before it could be cancelled")
	select {
	case err := <-second:
		t.Fatalf("the next cast ended too: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(next.release)
	require.NoError(t, <-second)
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
			done := startCast(authctx.WithSubject(context.Background(), "deployer"), c, o, func(spec *release.ReleaseSpec, p *Payloads) {
				ref := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "billing", Name: "rates"}
				spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
				p.Configmaps = map[string]*types.Configmap{ref.Key(): {Name: "rates", Namespace: "billing", Data: map[string]string{"k": "v"}}}
			})
			_, err := c.Cancel(authctx.WithSubject(context.Background(), "ci"), "default", "app", 0)
			require.ErrorIs(t, err, ErrCancelDenied)
			require.NotContains(t, err.Error(), "billing")
			close(o.release)
			require.NoError(t, <-done, "the cast went on")
		})
	}
}

func TestCancel_NeedsTheVerbForWhatTheServiceIsAllowed(t *testing.T) {
	c, o := newBlockingController(t, true)
	c.SetAdmission(authz.NewGate(allowAll{}))
	done := startCast(authctx.WithSubject(context.Background(), "admin"), c, o, func(spec *release.ReleaseSpec, p *Payloads) {
		*spec, *p = privSpec(false)
	})
	c.SetAdmission(authz.NewGate(castScoped{}))
	_, err := c.Cancel(authctx.WithSubject(context.Background(), "ci"), "default", "app", 0)
	require.ErrorIs(t, err, ErrCancelDenied)
	close(o.release)
	require.NoError(t, <-done)
}

func TestCancel_StopsACastThatWaitsForSpace(t *testing.T) {
	var free atomic.Uint64
	free.Store(100)
	c := NewController(orchestrator.NewFakeOrchestrator(), store.OpenTestBadgerStore(t, &free), log.NewTestLogger())
	spec, p := webRelease(false)
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Cast(context.Background(), spec, p)
		done <- err
	}()
	require.Eventually(t, func() bool { return c.locks.current("default", "app") != nil }, 5*time.Second, time.Millisecond)
	_, err := c.Cancel(context.Background(), "default", "app", 0)
	require.NoError(t, err)
	require.EqualError(t, <-done, "cancelled by `rune release cancel`")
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
	<-o.entered
	_, err = f.c.Cancel(authctx.WithSubject(context.Background(), "ci"), "default", "app", 0)
	require.ErrorIs(t, err, ErrCancelDenied)
	close(o.release)
	require.NoError(t, <-done)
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
	<-o.asked
	_, err = c.Cancel(context.Background(), "default", "app", 0)
	require.ErrorIs(t, err, release.ErrRollbackIncomplete)
	require.ErrorContains(t, err, "no luck")
}

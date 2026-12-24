package releasectl

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingOrch blocks the first CreateService until release is closed, so a
// test can hold a cast mid-apply. With honorCtx it also gives up when the
// cast's context ends; without, it models a call that ignores its context.
type blockingOrch struct {
	*orchestrator.FakeOrchestrator
	entered  chan struct{}
	release  chan struct{}
	honorCtx bool
	blocked  atomic.Bool
}

func (o *blockingOrch) CreateService(ctx context.Context, svc *types.Service) error {
	if o.blocked.CompareAndSwap(false, true) {
		close(o.entered)
		if o.honorCtx {
			select {
			case <-o.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			<-o.release
		}
	}
	return o.FakeOrchestrator.CreateService(ctx, svc)
}

func newBlockingController(t *testing.T, honorCtx bool) (*Controller, *blockingOrch) {
	t.Helper()
	o := &blockingOrch{
		FakeOrchestrator: orchestrator.NewFakeOrchestrator(),
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
		honorCtx:         honorCtx,
	}
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	c := NewController(o, st, log.NewTestLogger())
	c.verifyTimeout = 2 * time.Second
	c.teardownWait = 500 * time.Millisecond
	c.teardownPoll = 50 * time.Millisecond
	return c, o
}

func webRelease(detach bool) (release.ReleaseSpec, Payloads) {
	ref := svcRef("default", "web")
	return release.ReleaseSpec{
			Name: "app", Namespace: "default", Detach: detach,
			Resources: []release.DesiredResource{{Ref: ref}},
		}, Payloads{Services: map[string]*types.Service{
			ref.Key(): {Name: "web", Namespace: "default", Image: "nginx", Scale: 1},
		}}
}

const busyPattern = `^another cast of default/app is in progress \(revision 1, started \d+s ago\); retry when it finishes, ` +
	"or stop it with `rune release cancel app -n default --revision 1`$"

func TestCast_ASecondCastOfTheReleaseIsBusy(t *testing.T) {
	c, o := newBlockingController(t, true)
	ctx := context.Background()
	spec, p := webRelease(false)

	done := make(chan error, 1)
	go func() {
		_, _, err := c.Cast(ctx, spec, p)
		done <- err
	}()
	<-o.entered

	_, _, err := c.Cast(ctx, spec, p)
	require.ErrorIs(t, err, ErrReleaseBusy)
	assert.Regexp(t, busyPattern, err.Error())

	err = c.Uninstall(ctx, "default", "app", UninstallOptions{})
	require.ErrorIs(t, err, ErrReleaseBusy, "an uninstall waits for the cast too")

	close(o.release)
	require.NoError(t, <-done)

	rel, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err, "the lock is free once the cast returns")
	assert.Equal(t, 2, rel.Revision)
	assert.False(t, rel.UpdatedAt.IsZero(), "the returned release carries the stored timestamps")
}

func TestCast_DetachHoldsTheLockUntilExecuteEnds(t *testing.T) {
	c, o := newBlockingController(t, true)
	ctx := context.Background()
	spec, p := webRelease(true)

	rel, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)
	assert.Equal(t, types.ReleaseStatusPending, rel.Status)
	<-o.entered

	syncSpec, _ := webRelease(false)
	_, _, err = c.Cast(ctx, syncSpec, p)
	require.ErrorIs(t, err, ErrReleaseBusy, "the request returned, but its apply is still running")
	assert.Regexp(t, busyPattern, err.Error())

	close(o.release)
	require.Eventually(t, func() bool {
		_, _, err := c.Cast(ctx, syncSpec, p)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
}

// A detached apply that hangs on a call honouring its context ends at
// castTimeout: the release is recorded failed and the lock is free, long
// before the grace runs out.
func TestCast_TimeoutReleasesTheLock(t *testing.T) {
	c, o := newBlockingController(t, true)
	c.castTimeout = 300 * time.Millisecond
	c.castGrace = time.Hour
	ctx := context.Background()
	spec, p := webRelease(true)

	_, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)
	<-o.entered

	require.Eventually(t, func() bool {
		rel, err := c.releases.GetByName(ctx, "default", "app")
		return err == nil && rel.Status == types.ReleaseStatusFailed
	}, 5*time.Second, 20*time.Millisecond)

	c.castTimeout = 10 * time.Second
	syncSpec, _ := webRelease(false)
	require.Eventually(t, func() bool {
		_, _, err := c.Cast(ctx, syncSpec, p)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	rel, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	assert.Equal(t, 2, rel.Revision)
	assert.Equal(t, types.ReleaseStatusDeployed, rel.Status)
}

// A holder stuck in a call that ignores its context loses the lock once
// castTimeout+castGrace has passed. When it wakes, the revision check stops
// its record write from replacing the newer cast's.
func TestCast_TakesOverALockPastItsExpiry(t *testing.T) {
	c, o := newBlockingController(t, false)
	c.castTimeout = 200 * time.Millisecond
	c.castGrace = 100 * time.Millisecond
	ctx := context.Background()
	spec, p := webRelease(true)

	_, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)
	<-o.entered

	syncSpec, _ := webRelease(false)
	_, _, err = c.Cast(ctx, syncSpec, p)
	require.ErrorIs(t, err, ErrReleaseBusy)

	time.Sleep(350 * time.Millisecond)
	c.castTimeout = 10 * time.Second
	rel, _, err := c.Cast(ctx, syncSpec, p)
	require.NoError(t, err)
	assert.Equal(t, 2, rel.Revision)

	close(o.release)
	assert.Never(t, func() bool {
		got, err := c.releases.GetByName(ctx, "default", "app")
		return err != nil || got.Revision != 2 || got.Status != types.ReleaseStatusDeployed
	}, 500*time.Millisecond, 20*time.Millisecond, "the stale cast's failure write must not land")
}

// An uninstall that takes over a stuck cast writes at the same revision the
// cast holds. When the cast wakes, its write must still fail: otherwise it
// records Owns for what the uninstall pruned.
func TestUninstall_AStaleCastCannotReviveTheRecord(t *testing.T) {
	c, o := newBlockingController(t, false)
	c.castTimeout = 200 * time.Millisecond
	c.castGrace = 100 * time.Millisecond
	ctx := context.Background()
	spec, p := webRelease(true)

	_, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)
	<-o.entered

	time.Sleep(350 * time.Millisecond)
	c.castTimeout = 10 * time.Second
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{}))

	close(o.release)
	assert.Never(t, func() bool {
		got, err := c.releases.GetByName(ctx, "default", "app")
		return err != nil || got.Status != types.ReleaseStatusUninstalled || len(got.Owns) != 0
	}, 500*time.Millisecond, 20*time.Millisecond, "the stale cast's write must not land")
}

func TestReleaseLocks_AStaleUnlockKeepsTheNewHold(t *testing.T) {
	var l releaseLocks
	_, unlockOld, err := l.acquire("default", "app", opCast, 0)
	require.NoError(t, err)

	_, unlockNew, err := l.acquire("default", "app", opUninstall, time.Hour)
	require.NoError(t, err, "an expired hold is taken over")

	unlockOld()
	_, _, err = l.acquire("default", "app", opCast, time.Hour)
	var busy *BusyError
	require.ErrorAs(t, err, &busy, "the old holder's unlock must not free the new hold")
	assert.Equal(t, opUninstall, busy.Op)
	assert.Contains(t, err.Error(), "an uninstall of default/app is in progress")

	unlockNew()
	_, _, err = l.acquire("default", "app", opCast, time.Hour)
	require.NoError(t, err)
}

// --- the revision check, on a real Badger store ---

func castConfigRelease(t *testing.T, c *Controller) types.OwnerRef {
	t.Helper()
	ref := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}
	_, _, err := c.Cast(context.Background(), release.ReleaseSpec{
		Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: ref}},
	}, Payloads{Configmaps: map[string]*types.Configmap{
		ref.Key(): {Name: "cfg", Namespace: "default", Data: map[string]string{"k": "v"}},
	}})
	require.NoError(t, err)
	return ref
}

// overwriteRelease is a competing writer: it replaces the stored record.
func overwriteRelease(t *testing.T, cs *conflictStore, mutate func(*types.Release)) func() {
	return func() {
		var cur types.Release
		require.NoError(t, cs.BadgerStore.Get(context.Background(), types.ResourceTypeRelease, "default", "app", &cur))
		mutate(&cur)
		require.NoError(t, cs.BadgerStore.Update(context.Background(), types.ResourceTypeRelease, "default", "app", &cur))
	}
}

func TestRecords_SaveRefusesARecordThatMoved(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	castConfigRelease(t, c)
	recs := &records{repo: c.releases}

	cs.injectFor = types.ResourceTypeRelease
	cs.inject = overwriteRelease(t, cs, func(r *types.Release) {
		r.Revision = 2
		r.RenderedDigest = "other-cast"
	})
	err := recs.Save(ctx, &types.Release{Name: "app", Namespace: "default", Revision: 2, RenderedDigest: "this-cast"}, 1)
	require.ErrorIs(t, err, release.ErrReleaseConflict)

	got, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	assert.Equal(t, "other-cast", got.RenderedDigest, "the other writer's record stands")
}

func TestRecords_SaveRetriesWhenTheRevisionDidNotMove(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	castConfigRelease(t, c)
	recs := &records{repo: c.releases}

	cs.injectFor = types.ResourceTypeRelease
	cs.inject = overwriteRelease(t, cs, func(r *types.Release) { r.Status = types.ReleaseStatusFailed })
	require.NoError(t, recs.Save(ctx, &types.Release{
		Name: "app", Namespace: "default", Revision: 2, Status: types.ReleaseStatusPending,
	}, 1))

	got, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	assert.Equal(t, 2, got.Revision)
	assert.False(t, got.CreatedAt.IsZero(), "a save keeps the record's creation time")
}

func TestRecords_CreateRefusesAnExistingRecord(t *testing.T) {
	c, _ := newConflictController(t)
	castConfigRelease(t, c)
	err := (&records{repo: c.releases}).Save(context.Background(), &types.Release{Name: "app", Namespace: "default", Revision: 1}, 0)
	require.ErrorIs(t, err, release.ErrReleaseConflict)
}

// A cast that lands while an uninstall prunes owns resources the uninstall
// never saw. Clearing Owns then would orphan them.
func TestUninstall_RefusesToClearOwnsAfterACastTookOver(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	ref := castConfigRelease(t, c)
	other := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "other"}

	cs.injectFor, cs.injectSkip = types.ResourceTypeRelease, 1 // after the status write
	cs.inject = overwriteRelease(t, cs, func(r *types.Release) {
		r.Revision = 2
		r.Operation = "a-later-cast"
		r.Owns = []types.OwnerRef{ref, other}
	})
	err := c.Uninstall(ctx, "default", "app", UninstallOptions{})
	require.ErrorIs(t, err, release.ErrReleaseConflict)

	got, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	assert.Equal(t, 2, got.Revision)
	assert.Len(t, got.Owns, 2)
}

func TestUninstall_KeepsAConcurrentFieldChange(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	castConfigRelease(t, c)

	cs.injectFor, cs.injectSkip = types.ResourceTypeRelease, 1
	cs.inject = overwriteRelease(t, cs, func(r *types.Release) { r.RenderedDigest = "edited" })
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{}))

	got, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	assert.Equal(t, types.ReleaseStatusUninstalled, got.Status)
	assert.Empty(t, got.Owns)
	assert.Equal(t, "edited", got.RenderedDigest, "the write-back sets its own fields only")
}

// createOnce models the real orchestrator's create, which refuses an existing
// service. The first call blocks until release, ignoring its context.
type createOnce struct{ *blockingOrch }

func (o *createOnce) CreateService(ctx context.Context, svc *types.Service) error {
	if o.blocked.CompareAndSwap(false, true) {
		close(o.entered)
		<-o.release
	}
	if _, err := o.FakeOrchestrator.GetService(ctx, svc.Namespace, svc.Name); err == nil {
		return fmt.Errorf("service %s already exists", svc.Name)
	}
	return o.FakeOrchestrator.CreateService(ctx, svc)
}

// A stuck atomic cast loses its lock; a new cast creates web. When the stuck
// create returns "already exists", the stale cast rolls back, and its
// rollback must not delete the new cast's service.
func TestCast_AStaleRollbackLeavesTheNewCastsService(t *testing.T) {
	c, bo := newBlockingController(t, false)
	o := &createOnce{bo}
	c.orch = o
	c.castTimeout = 200 * time.Millisecond
	c.castGrace = 100 * time.Millisecond
	ctx := context.Background()
	spec, p := webRelease(true)
	spec.Atomic = true

	_, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)
	<-o.entered

	time.Sleep(350 * time.Millisecond)
	c.castTimeout = 10 * time.Second
	syncSpec, _ := webRelease(false)
	rel, _, err := c.Cast(ctx, syncSpec, p)
	require.NoError(t, err)
	require.Equal(t, 2, rel.Revision)

	close(o.release)
	assert.Never(t, func() bool {
		_, err := o.GetService(ctx, "default", "web")
		return err != nil
	}, 500*time.Millisecond, 20*time.Millisecond, "the stale rollback deleted the new cast's service")
}

// A later revision's stamp means a cast that took the release over wrote
// it. A holder of an earlier revision neither prunes nor reverts it.
func TestApplier_LeavesALaterRevisionsResourcesAlone(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	ref := svcRef("default", "web")
	newer := appStamp
	newer.Revision = 2
	require.NoError(t, c.orch.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:2", Scale: 1, Metadata: &types.ServiceMetadata{OwnedBy: &newer}}))

	older := appStamp
	older.Revision = 1
	a := &applier{c: c, stamp: older, pre: map[string]preImage{ref.Key(): {Existed: false}}}
	require.NoError(t, a.Revert(ctx, ref))
	_, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err, "revert of a create left the later revision's service")

	a = &applier{c: c, stamp: older}
	require.NoError(t, a.Prune(ctx, ref))
	svc, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Nil(t, svc.Metadata.DeletionTimestamp, "prune left the later revision's service")

	old := &types.Service{ID: "web-id", Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1,
		Metadata: &types.ServiceMetadata{OwnedBy: &older}}
	a = &applier{c: c, stamp: older, pre: map[string]preImage{ref.Key(): {Existed: true, Service: old}}}
	require.Error(t, a.Revert(ctx, ref))
	svc, err = c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "nginx:2", svc.Image, "revert restored over the later revision's service")
}

// An uninstall taken over mid-prune must stop: the record no longer carries
// its Operation, and a purge would delete the new holder's record.
func TestUninstall_PurgeStopsIfTheRecordWasTakenOver(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	castConfigRelease(t, c)

	cs.beforeDeleteFunc = overwriteRelease(t, cs, func(r *types.Release) { r.Operation = "a-later-cast" })
	err := c.Uninstall(ctx, "default", "app", UninstallOptions{Purge: true})
	require.ErrorIs(t, err, release.ErrReleaseConflict)
	_, err = c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err, "the record stands")
}

// The takeover lands after the uninstall's last look at the record, as the
// purge deletes it. Only a check inside the delete's transaction sees it.
func TestUninstall_PurgeKeepsARecordTakenOverAsItDeletes(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	castConfigRelease(t, c)

	cs.deleteFuncFor = types.ResourceTypeRelease
	cs.beforeDeleteFunc = overwriteRelease(t, cs, func(r *types.Release) { r.Operation = "a-later-cast" })
	err := c.Uninstall(ctx, "default", "app", UninstallOptions{Purge: true})
	require.ErrorIs(t, err, release.ErrReleaseConflict)
	_, err = c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err, "the record stands")
}

func TestApplier_StopsOnceTheRecordIsTakenOver(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	ref := castConfigRelease(t, c)
	overwriteRelease(t, cs, func(r *types.Release) { r.Operation = "a-later-cast" })()

	stamp := appStamp
	stamp.Revision = 1
	a := &applier{c: c, stamp: stamp, op: "this-cast"}
	require.ErrorIs(t, a.Prune(ctx, ref), release.ErrReleaseConflict)
	_, err := c.configs.Get(ctx, "default", "cfg")
	require.NoError(t, err, "nothing was pruned")
}

// An uninstall that takes over a stuck atomic cast prunes what the cast
// updated. When the cast wakes and rolls back, the configmap is gone, so
// its revert would recreate it: no stamp is left to refuse that, only the
// record's Operation.
func TestCast_AStaleRollbackDoesNotRecreateWhatAnUninstallPruned(t *testing.T) {
	c, bo := newBlockingController(t, false)
	o := &createOnce{bo}
	c.orch = o
	ctx := context.Background()
	cfg := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}
	cfgPayload := func(v string) map[string]*types.Configmap {
		return map[string]*types.Configmap{cfg.Key(): {Name: "cfg", Namespace: "default", Data: map[string]string{"k": v}}}
	}
	_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: cfg}}}, Payloads{Configmaps: cfgPayload("v1")})
	require.NoError(t, err)

	c.castTimeout = 200 * time.Millisecond
	c.castGrace = 100 * time.Millisecond
	spec, p := webRelease(true)
	spec.Atomic = true
	spec.Resources = append(spec.Resources, release.DesiredResource{Ref: cfg})
	p.Configmaps = cfgPayload("v2")
	_, _, err = c.Cast(ctx, spec, p)
	require.NoError(t, err)
	<-o.entered

	time.Sleep(350 * time.Millisecond)
	c.castTimeout = 10 * time.Second
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{}))
	_, err = c.configs.Get(ctx, "default", "cfg")
	require.Error(t, err, "the uninstall pruned the configmap")
	// Someone else takes the name, so the stale create fails and rolls back.
	require.NoError(t, o.FakeOrchestrator.CreateService(ctx, &types.Service{ID: "other-id", Name: "web",
		Namespace: "default", Image: "nginx:1", Metadata: &types.ServiceMetadata{OwnedBy: &types.OwnedBy{Release: "other"}}}))

	close(o.release)
	assert.Never(t, func() bool {
		_, err := c.configs.Get(ctx, "default", "cfg")
		return err == nil
	}, 500*time.Millisecond, 20*time.Millisecond, "the stale rollback recreated what the uninstall pruned")
}

// An uninstall taken over between two prunes leaves the second resource to
// the new holder.
func TestUninstall_StopsPruningOnceTheRecordIsTakenOver(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	a := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "a"}
	b := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "b"}
	data := map[string]string{"k": "v"}
	_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: a}, {Ref: b}}}, Payloads{Configmaps: map[string]*types.Configmap{
		a.Key(): {Name: "a", Namespace: "default", Data: data},
		b.Key(): {Name: "b", Namespace: "default", Data: data},
	}})
	require.NoError(t, err)

	cs.beforeDeleteFunc = overwriteRelease(t, cs, func(r *types.Release) { r.Operation = "a-later-cast" })
	err = c.Uninstall(ctx, "default", "app", UninstallOptions{})
	require.ErrorIs(t, err, release.ErrReleaseConflict)
	_, errA := c.configs.Get(ctx, "default", "a")
	_, errB := c.configs.Get(ctx, "default", "b")
	assert.True(t, (errA == nil) != (errB == nil), "exactly one was pruned before the takeover: a=%v b=%v", errA, errB)
}

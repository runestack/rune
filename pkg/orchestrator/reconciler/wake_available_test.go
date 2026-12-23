package reconciler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/orchestrator/queue"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// becomeReady makes inst ready now, which starts its minimum-ready window.
func becomeReady(t *testing.T, ctx context.Context, st *store.TestStore, inst types.Instance) {
	t.Helper()
	now := time.Now()
	inst.Status, inst.LastTransitionAt, inst.ReadyChangedAt = types.InstanceStatusRunning, &now, nil
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
}

// wokenWhenAvailable checks that the passes before the window ends wake the
// service exactly when it ends, then runs the woken pass. It runs two: what
// the first changes in the store sets off another.
func wokenWhenAvailable(t *testing.T, ctx context.Context, r *Reconciler, svc *types.Service) {
	t.Helper()
	r.queue = queue.New("test", queue.DefaultRateLimiter())
	t.Cleanup(r.queue.ShutDown)
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, reload(t, ctx, r.store.(*store.TestStore), svc)))
	}
	time.Sleep(svc.ResolveUpdateParams().MinReady - time.Millisecond)
	synctest.Wait()
	require.Zero(t, r.queue.Len(), "woken before the window ended")
	time.Sleep(time.Millisecond)
	synctest.Wait()
	require.Equal(t, 1, r.queue.Len(), "not woken when the window ended")
	key, _ := r.queue.Get()
	defer r.queue.Done(key)
	require.NoError(t, r.syncService(ctx, key))
}

// The next outdated instance is replaced once the last replacement leaves
// its minimum-ready window, though nothing writes to the store then.
func TestReconcile_WakesTheRepairOfOutdatedInstances(t *testing.T) {
	for name, stateful := range map[string]bool{"stateless": false, "stateful": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, st, sr, r, svc := repairFixture(t, stateful)
				require.NoError(t, r.reconcileService(ctx, svc))
				require.Equal(t, 2, staleLeft(t, ctx, st, sr))
				for _, inst := range liveInstances(t, ctx, st) {
					if sr.stale[inst.ID] == "" {
						sr.StatusResults[inst.ID] = types.InstanceStatusRunning
						becomeReady(t, ctx, st, inst)
					}
				}
				wokenWhenAvailable(t, ctx, r, reload(t, ctx, st, svc))
				require.Equal(t, 1, staleLeft(t, ctx, st, sr), "the woken pass replaces the next one")
			})
		})
	}
}

// updateUnderWay is an update to template 2 of a service of three that
// keeps two serving: two old instances, and a replacement in its window.
func updateUnderWay(t *testing.T, dependsOnAbsent bool) (context.Context, *store.TestStore, *Reconciler, *types.Service) {
	t.Helper()
	ctx, st, tr, r := updateFixture(t)
	svc := updateSvc(t, ctx, st, 3, 2)
	two := 2
	svc.UpdateStrategy = &types.UpdateStrategy{MinServing: &two}
	if dependsOnAbsent {
		svc.Dependencies = []types.DependencyRef{{Service: "absent", Namespace: "default"}}
	}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	seedInstance(t, ctx, st, tr, svc, "api-old-a", 1, time.Minute)
	seedInstance(t, ctx, st, tr, svc, "api-old-b", 1, time.Minute)
	seedInstance(t, ctx, st, tr, svc, "api-new", 2, 0)
	return ctx, st, r, svc
}

// While a dependency holds creates, an old instance can still be retired
// once a replacement is available.
func TestReconcile_WakesAnUpdateWhoseCreatesAreHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, st, r, svc := updateUnderWay(t, true)
		wokenWhenAvailable(t, ctx, r, svc)
		require.Len(t, liveInstances(t, ctx, st), 2, "the woken pass retires an old instance")
	})
}

// An update that creates a replacement while another is in its window
// retires the next old instance once that one is available.
func TestReconcile_WakesAnUpdateThatCreatedOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, st, r, svc := updateUnderWay(t, false)
		wokenWhenAvailable(t, ctx, r, svc)
		require.Len(t, liveInstances(t, ctx, st), 2, "the woken pass retires an old instance")
	})
}

// The pass a window's end wakes sets no further wake for it.
func TestReconcile_AnEndedWindowWakesOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, st, tr, r := updateFixture(t)
		svc := updateSvc(t, ctx, st, 1, 2)
		seedInstance(t, ctx, st, tr, svc, "api-new", 2, 0)
		wokenWhenAvailable(t, ctx, r, svc)
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Zero(t, r.queue.Len())
	})
}

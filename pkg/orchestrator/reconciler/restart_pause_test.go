package reconciler

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/orchestrator/queue"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// holder is the instance that fills the slot of that name, nil if none does.
func holder(t *testing.T, ctx context.Context, st *store.TestStore, name string) *types.Instance {
	t.Helper()
	for _, inst := range liveInstances(t, ctx, st) {
		if inst.Name == name && inst.CountsTowardScale() {
			return &inst
		}
	}
	return nil
}

// endedAgo moves the end of a kept record back, as if that much time had
// passed since.
func endedAgo(t *testing.T, ctx context.Context, st *store.TestStore, id string, d time.Duration) {
	t.Helper()
	inst, err := st.GetInstanceByID(ctx, "default", id)
	require.NoError(t, err)
	at := time.Now().Add(-d)
	inst.FailedAt = &at
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", id, inst))
}

func streak(inst *types.Instance) int {
	if inst.Metadata == nil {
		return 0
	}
	return inst.Metadata.RestartStreak
}

// pauseFixture fails api-1 once, the first way given, and returns the
// replacement, which started at once.
func pauseFixture(t *testing.T, stateful bool, first string) (context.Context, *store.TestStore, *exitRunner, *Reconciler, *types.Service, *recordingEventLog, *types.Instance) {
	t.Helper()
	ctx, st, rn, r, svc, events := failureFixture(t, stateful)
	switch first {
	case "crash":
		rn.codes["api-1"] = 3
	case "exit 0":
		rn.codes["api-1"] = 0 // shows as stopped, not failed
	case "health check":
		inst, err := st.GetInstanceByID(ctx, "default", "api-1")
		require.NoError(t, err)
		require.NoError(t, r.instanceController.(*instancectl.Controller).RestartInstance(ctx, inst, instancectl.RestartReasonHealthCheckFailure))
	}
	// The second pass is the one the kept record's change starts: one that
	// ended with code 0 shows as stopped, and is only found ended when the
	// first pass comes to update it.
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	next := holder(t, ctx, st, "api-1")
	require.NotNil(t, next, "the first restart doesn't wait")
	require.NotEqual(t, "api-1", next.ID)
	assert.Equal(t, 1, restarts(next))
	assert.Equal(t, 1, streak(next))
	return ctx, st, rn, r, svc, events, next
}

// A slot that fails again soon after a restart waits before the next one,
// however it failed each time: one count, one schedule. Nothing of it is held
// in memory, so a runed restart doesn't end the pause; and the other replicas
// go on.
func TestReconcile_PausesARestartAfterFailingAgainSoon(t *testing.T) {
	ways := []string{"crash", "exit 0", "health check"}
	for _, first := range ways {
		for _, again := range ways {
			for _, stateful := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s,%s/stateful=%v", first, again, stateful), func(t *testing.T) {
					pausesARestart(t, stateful, first, again)
				})
			}
		}
	}
}

func pausesARestart(t *testing.T, stateful bool, first, again string) {
	ctx, st, rn, r, svc, events, next := pauseFixture(t, stateful, first)

	switch again {
	case "crash":
		rn.codes[next.ID] = 3
	case "exit 0":
		rn.codes[next.ID] = 0
	case "health check":
		// The health controller drains the instance before it
		// stops it; the service is reconciled meanwhile.
		rn.onStop = func() { require.NoError(t, r.reconcileService(ctx, svc)) }
		require.NoError(t, r.instanceController.(*instancectl.Controller).RestartInstance(ctx, next, instancectl.RestartReasonHealthCheckFailure))
		rn.onStop = nil
	}
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	assert.Nil(t, holder(t, ctx, st, "api-1"), "it waits")
	for _, other := range []string{"api-0", "api-2"} {
		assert.NotNil(t, holder(t, ctx, st, other))
	}
	kept, err := st.GetInstanceByID(ctx, "default", next.ID)
	require.NoError(t, err)
	assert.Equal(t, types.InstanceStatusFailed, kept.Status)
	assert.Equal(t, types.ServiceReasonRestartBackoff, kept.StatusReason)
	assert.Contains(t, kept.StatusMessage, "after 2 failures in a row")
	svcNow, err := st.GetService(ctx, "default", "api")
	require.NoError(t, err)
	assert.Equal(t, types.ServiceStatusDeploying, svcNow.Status)
	assert.Equal(t, types.ServiceReasonRestartBackoff, svcNow.StatusReason)
	how := map[string]string{"crash": "its container exited with code 3", "exit 0": "its container exited with code 0",
		"health check": "its health check failed"}[again]
	// A cast that starts during the pause sees no crash: this says why it waits.
	assert.Contains(t, svcNow.StatusMessage, "api-1 keeps failing: "+how+"; it is replaced at ")
	assert.Len(t, events.failures(), 2, "each failure once")
	original, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	assert.Equal(t, types.InstanceStatusDeleted, original.Status, "one kept record per slot")

	// A runed that starts again finds the pause in the records.
	restarted := &Reconciler{store: st, instanceController: r.instanceController,
		healthController: r.healthController, logger: r.logger}
	require.NoError(t, restarted.reconcileService(ctx, svc))
	assert.Nil(t, holder(t, ctx, st, "api-1"), "the pause isn't over")

	endedAgo(t, ctx, st, next.ID, 11*time.Second)
	require.NoError(t, restarted.reconcileService(ctx, svc))
	after := holder(t, ctx, st, "api-1")
	require.NotNil(t, after, "the pause of 10s is over")
	assert.Equal(t, 2, restarts(after))
	assert.Equal(t, 2, streak(after))
}

// A new version, or `rune restart`, which makes one, doesn't wait out the
// pause, and starts the count again.
func TestReconcile_ANewVersionEndsAPause(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			ctx, st, rn, r, svc, _, next := pauseFixture(t, stateful, "crash")
			rn.codes[next.ID] = 3
			require.NoError(t, r.reconcileService(ctx, svc))
			require.Nil(t, holder(t, ctx, st, "api-1"))

			svc.Metadata.Generation++
			svc.Metadata.TemplateGeneration = 2
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			after := holder(t, ctx, st, "api-1")
			require.NotNil(t, after)
			assert.Equal(t, int64(2), after.Metadata.ServiceGeneration)
			assert.Zero(t, restarts(after))
			assert.Zero(t, streak(after))
		})
	}
}

// A slot that ran long enough before it failed starts the schedule over.
func TestReconcile_ALongRunIsForgiven(t *testing.T) {
	ctx, st, rn, r, svc, _, next := pauseFixture(t, false, "crash")
	first, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	first.CreatedAt = time.Now().Add(-20 * time.Minute) // still the older one
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", first.ID, first))
	next.CreatedAt = time.Now().Add(-11 * time.Minute)
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", next.ID, next))
	rn.codes[next.ID] = 3
	require.NoError(t, r.reconcileService(ctx, svc))
	after := holder(t, ctx, st, "api-1")
	require.NotNil(t, after, "no pause")
	assert.Equal(t, 2, restarts(after), "the count goes on")
	assert.Equal(t, 1, streak(after))
}

// Only failures of the instance itself pause: a container removed by hand is
// replaced at once each time.
func TestReconcile_ALostContainerIsReplacedAtOnce(t *testing.T) {
	ctx, st, rn, r, svc, _ := failureFixture(t, false)
	for range 2 {
		for _, inst := range liveInstances(t, ctx, st) {
			if inst.CountsTowardScale() && inst.Name != "api-0" && inst.Name != "api-2" {
				rn.errs[inst.ID] = fmt.Errorf("no container: %w", errdefs.ErrNotFound)
			}
		}
		require.NoError(t, r.reconcileService(ctx, svc))
		live := 0
		for _, inst := range liveInstances(t, ctx, st) {
			if inst.CountsTowardScale() && rn.errs[inst.ID] == nil {
				live++
			}
		}
		assert.Equal(t, 3, live)
	}
}

// A paused slot holds its place against a new name, but not against another
// restarted one, which may be all the service needs after a scale down.
func TestReconcile_APauseDoesntHoldBackAnotherRestart(t *testing.T) {
	ctx, st, rn, r, svc, _, next := pauseFixture(t, false, "crash")
	rn.codes[next.ID] = 3
	require.NoError(t, r.reconcileService(ctx, svc))
	require.Nil(t, holder(t, ctx, st, "api-1"))

	rn.codes["api-2"] = 3
	svc.Scale = 2
	svc.Metadata.Generation++
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	assert.Nil(t, holder(t, ctx, st, "api-1"), "it still waits")
	assert.NotNil(t, holder(t, ctx, st, "api-0"))
	assert.NotNil(t, holder(t, ctx, st, "api-2"), "replaced at once")
}

// Dependencies that aren't ready hold new slots back, not restarted ones; a
// paused slot still says why it waits and is filled when the pause ends.
func TestReconcile_APauseWhileDependenciesAreNotReady(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			ctx, st, rn, r, svc, _, next := pauseFixture(t, stateful, "crash")
			rn.codes[next.ID] = 3
			require.NoError(t, r.reconcileService(ctx, svc))
			svc.Dependencies = []types.DependencyRef{{Service: "absent", Namespace: "default"}}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Nil(t, holder(t, ctx, st, "api-1"))
			svcNow, err := st.GetService(ctx, "default", "api")
			require.NoError(t, err)
			assert.Equal(t, types.ServiceReasonRestartBackoff, svcNow.StatusReason)

			endedAgo(t, ctx, st, next.ID, 11*time.Second)
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.NotNil(t, holder(t, ctx, st, "api-1"))
		})
	}
}

// A container can end after the pass read the runner, and is then only found
// ended when the pass comes to update it. It ends as any other that crashed:
// its record is kept, and the replacement waits as after any failure.
func TestReconcile_EndingAfterThePassReadTheRunner(t *testing.T) {
	for _, code := range []int{0, 3} {
		t.Run(fmt.Sprintf("code=%d", code), func(t *testing.T) {
			ctx, st, rn, r, svc, events, next := pauseFixture(t, false, "crash")
			rn.endOnCheck = map[string]int{next.ID: code}
			for range 2 {
				require.NoError(t, r.reconcileService(ctx, svc))
			}
			assert.Nil(t, holder(t, ctx, st, "api-1"), "it waits")
			kept, err := st.GetInstanceByID(ctx, "default", next.ID)
			require.NoError(t, err)
			assert.Equal(t, types.InstanceStatusFailed, kept.Status)
			assert.Len(t, events.failures(), 2)
		})
	}
}

// Whoever scales a stopped service up again means it to start at once.
func TestReconcile_AStopEndsAPause(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			ctx, st, rn, r, svc, _, next := pauseFixture(t, stateful, "crash")
			rn.codes[next.ID] = 3
			require.NoError(t, r.reconcileService(ctx, svc))
			require.Nil(t, holder(t, ctx, st, "api-1"))
			for _, scale := range []int{0, 3} {
				svc.Scale = scale
				svc.Metadata.Generation++
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
				for range 2 {
					require.NoError(t, r.reconcileService(ctx, svc))
				}
			}
			assert.NotNil(t, holder(t, ctx, st, "api-1"), "it doesn't wait")
			svcNow, err := st.GetService(ctx, "default", "api")
			require.NoError(t, err)
			assert.NotEqual(t, types.ServiceReasonRestartBackoff, svcNow.StatusReason)
		})
	}
}

// A paused slot of a stateful service keeps its place in a scale down: the
// replica that holds its data is the one to come back, not a higher one.
func TestReconcile_APausedSlotKeepsItsPlaceInAScaleDown(t *testing.T) {
	ctx, st, rn, r, svc, _, next := pauseFixture(t, true, "crash")
	rn.codes[next.ID] = 3
	require.NoError(t, r.reconcileService(ctx, svc))
	require.Nil(t, holder(t, ctx, st, "api-1"))

	svc.Scale = 2
	svc.Metadata.Generation++
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	assert.Nil(t, holder(t, ctx, st, "api-2"), "removed for the paused slot")
	assert.NotNil(t, holder(t, ctx, st, "api-0"))
	assert.Nil(t, holder(t, ctx, st, "api-1"), "it still waits")
	svcNow, err := st.GetService(ctx, "default", "api")
	require.NoError(t, err)
	assert.Equal(t, types.ServiceReasonRestartBackoff, svcNow.StatusReason, "not done")
}

// After the clock was set back, a kept record lies in the future: it would
// hold its slot until then and stay newer than every replacement, also after
// `rune restart`. A pass moves it to now once, so the pause is a normal one.
func TestReconcile_TheClockSetBackGivesANormalPause(t *testing.T) {
	ctx, st, rn, r, svc, _, next := pauseFixture(t, false, "crash")
	rn.codes[next.ID] = 3
	require.NoError(t, r.reconcileService(ctx, svc))
	require.Nil(t, holder(t, ctx, st, "api-1"))
	kept, err := st.GetInstanceByID(ctx, "default", next.ID)
	require.NoError(t, err)
	ahead := func(at time.Time) time.Time { return at.Add(2 * time.Hour) }
	kept.CreatedAt, *kept.FailedAt, kept.UpdatedAt = ahead(kept.CreatedAt), ahead(*kept.FailedAt), ahead(kept.UpdatedAt)
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", kept.ID, kept))

	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Nil(t, holder(t, ctx, st, "api-1"), "no pause")
	kept, err = st.GetInstanceByID(ctx, "default", next.ID)
	require.NoError(t, err)
	now := time.Now()
	assert.False(t, kept.CreatedAt.After(now) || kept.FailedAt.After(now) || kept.UpdatedAt.After(now), "still ahead")
	at := instancectl.RestartAt(svc, kept)
	assert.WithinDuration(t, now.Add(10*time.Second), at, 2*time.Second, "not the second pause in a row")

	// `rune restart`, then scale up: one api-1, newer than the record.
	svc.Metadata.Generation++
	svc.Metadata.TemplateGeneration = svc.Metadata.Generation
	svc.Scale = 4
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	named := 0
	for _, inst := range liveInstances(t, ctx, st) {
		if inst.Name == "api-1" && inst.CountsTowardScale() {
			named++
		}
	}
	assert.Equal(t, 1, named, "api-1 not replaced, or twice")
}

// keptOps fails every restart with err, as when the container can't be stopped
// or another teardown of it runs.
type keptOps struct {
	InstanceOps
	err error
}

func (k keptOps) RestartInstance(context.Context, *types.Instance, instancectl.RestartReason) error {
	return k.err
}

// A crashed container that couldn't be stopped may still run: nothing may start
// beside it, on the same volume if it has one.
func TestReconcile_NoReplacementBesideAContainerThatMayRun(t *testing.T) {
	for name, err := range map[string]error{"kept": instancectl.ErrInstanceKept, "stop failed": errors.New("daemon busy")} {
		for _, stateful := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stateful=%v", name, stateful), func(t *testing.T) {
				ctx, st, rn, r, svc, _ := failureFixture(t, stateful)
				r.instanceController = keptOps{InstanceOps: r.instanceController, err: err}
				rn.codes["api-1"] = 3
				for range 2 {
					require.NoError(t, r.reconcileService(ctx, svc))
				}
				for _, inst := range liveInstances(t, ctx, st) {
					if inst.ID != "api-1" {
						assert.NotEqual(t, "api-1", inst.Name, "started beside it")
					}
				}
			})
		}
	}
}

// The service is woken when the first of its pauses ends, not the last.
func TestHoldPaused_WakesAtTheFirstEnd(t *testing.T) {
	r := &Reconciler{logger: log.NewTestLogger(), queue: queue.New("t", queue.DefaultRateLimiter())}
	t.Cleanup(r.queue.ShutDown)
	svc := &types.Service{Name: "api", Namespace: "default"}
	now := time.Now()
	err := r.holdPaused(svc, []pausedSlot{{Name: "api-1", Until: now.Add(time.Hour)}, {Name: "api-0", Until: now.Add(50 * time.Millisecond)}})
	assert.Contains(t, err.Error(), "api-0 keeps failing")
	woken := make(chan string, 1)
	go func() { key, _ := r.queue.Get(); woken <- key }()
	select {
	case key := <-woken:
		assert.Equal(t, serviceKey(svc), key)
	case <-time.After(5 * time.Second):
		t.Fatal("not woken")
	}
}

// A new instance never takes the name of a paused one: it would count as its
// replacement, and start without the pause.
func TestReconcile_ANewNameIsNeverAPausedOne(t *testing.T) {
	ctx, st, rn, r, svc, _, next := pauseFixture(t, false, "crash")
	rn.codes[next.ID] = 3
	require.NoError(t, r.reconcileService(ctx, svc))
	require.Nil(t, holder(t, ctx, st, "api-1"))

	suffixes := []string{"1", "new"} // the paused name first
	old := nameSuffix
	nameSuffix = func() string { s := suffixes[0]; suffixes = suffixes[1:]; return s }
	t.Cleanup(func() { nameSuffix = old })
	svc.Scale = 4
	svc.Metadata.Generation++
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Nil(t, holder(t, ctx, st, "api-1"), "it still waits")
	assert.NotNil(t, holder(t, ctx, st, "api-new"))
}

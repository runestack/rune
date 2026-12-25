package reconciler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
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
	case "health check":
		inst, err := st.GetInstanceByID(ctx, "default", "api-1")
		require.NoError(t, err)
		require.NoError(t, r.instanceController.(*instancectl.Controller).RestartInstance(ctx, inst, instancectl.RestartReasonHealthCheckFailure))
	}
	require.NoError(t, r.reconcileService(ctx, svc))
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
	ways := []string{"crash", "health check"}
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
	assert.Contains(t, svcNow.StatusMessage, "api-1 keeps failing; it is replaced at ")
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

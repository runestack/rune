package instance

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The caller's copy can be older than the end of the teardown it shows.
func TestFinishTeardown_OnlyTakesAbandonedOnes(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	inst := &types.Instance{ID: "a", Name: "a", Namespace: "default", Status: types.InstanceStatusFailed, UpdatedAt: time.Now()}
	require.NoError(t, ts.CreateInstance(ctx, inst))
	seen := *inst
	seen.Status = types.InstanceStatusTerminating

	done, err := c.FinishTeardown(ctx, &seen, true)
	require.NoError(t, err)
	assert.False(t, done, "it was marked failed meanwhile")

	gone := seen
	gone.ID = "gone"
	done, err = c.FinishTeardown(ctx, &gone, true)
	require.NoError(t, err)
	assert.False(t, done)

	inst.Status = types.InstanceStatusTerminating
	require.NoError(t, ts.Update(ctx, types.ResourceTypeInstance, "default", "a", inst))
	end, endToo := c.teardowns.begin("a"), c.teardowns.begin("a")
	for _, f := range []func(){end, endToo} {
		done, err = c.FinishTeardown(ctx, &seen, true)
		require.NoError(t, err)
		assert.False(t, done, "somebody is on it")
		assert.Empty(t, tr.RemovedInstances)
		f()
	}
	done, err = c.FinishTeardown(ctx, &seen, true)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, []string{"a"}, tr.RemovedInstances)
	assert.Empty(t, c.teardowns.running)
}

// stoppingRunner calls during while it stops an instance for the first time.
type stoppingRunner struct {
	*runner.TestRunner
	during func()
}

func (r *stoppingRunner) Stop(ctx context.Context, inst *types.Instance, timeout time.Duration) error {
	if during := r.during; during != nil {
		r.during = nil
		during()
	}
	return r.TestRunner.Stop(ctx, inst, timeout)
}

// A health check can fail while the container is being stopped. A restart
// would then stop it a second time and mark it Failed, and a reconcile before
// the teardown's own write would create a replacement that nobody asked for.
func TestRestartInstance_LeavesARunningTeardownAlone(t *testing.T) {
	for name, teardown := range map[string]func(*Controller, context.Context, *types.Instance) error{
		"stop":       (*Controller).StopInstance,
		"delete":     (*Controller).DeleteInstance,
		"try delete": (*Controller).TryDeleteInstance,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, tr, c := setupTestController(t)
			sr := &stoppingRunner{TestRunner: tr}
			mgr := manager.NewTestRunnerManager(nil)
			mgr.SetDockerRunner(sr)
			mgr.SetProcessRunner(sr)
			c.runnerManager = mgr
			require.NoError(t, st.CreateService(ctx, &types.Service{ID: "db", Name: "db", Namespace: "default", Image: "x", Scale: 1}))
			inst := &types.Instance{ID: "a", Name: "db-0", Namespace: "default", ServiceID: "db", ServiceName: "db",
				Runner: types.RunnerTypeDocker, Status: types.InstanceStatusRunning, ContainerID: "c"}
			require.NoError(t, st.CreateInstance(ctx, inst))

			stopped := false
			sr.during = func() {
				stopped = true
				failing := *inst
				// The reconciler waits for the other teardown then.
				require.ErrorIs(t, c.RestartInstance(ctx, &failing, RestartReasonHealthCheckFailure), ErrInstanceKept)
				got, err := st.GetInstanceByID(ctx, "default", "a")
				require.NoError(t, err)
				assert.NotEqual(t, types.InstanceStatusFailed, got.Status, "marked for a replacement")
				assert.Empty(t, got.FailureReason)
			}
			require.NoError(t, teardown(c, ctx, inst))
			assert.True(t, stopped)
			assert.Equal(t, []string{"a"}, sr.GetStoppedInstances(), "stopped once")
		})
	}
}

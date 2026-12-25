package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/types"
)

type endedRunner struct {
	*runner.TestRunner
	bounded *bool // whether it was asked with a deadline
	err     error
}

func (r endedRunner) ExitCode(ctx context.Context, _ *types.Instance) (int, bool, error) {
	_, *r.bounded = ctx.Deadline()
	return 3, true, r.err
}

// Whoever tears the instance down records the reason first, and stopping the
// container can look like a crash.
func TestRecordFailure_NotWhileItIsTornDown(t *testing.T) {
	ctx, st, tr, c := setupTestController(t)
	mgr := manager.NewTestRunnerManager(nil)
	var bounded bool
	mgr.SetDockerRunner(endedRunner{tr, &bounded, nil})
	mgr.SetProcessRunner(endedRunner{tr, &bounded, nil})
	c.runnerManager = mgr
	rec := &seenEvents{}
	c.events = rec
	now := time.Now()
	inst := &types.Instance{ID: "a", Name: "a", Namespace: "default", Status: types.InstanceStatusRunning, ContainerEverCreatedAt: &now}
	require.NoError(t, st.CreateInstance(ctx, inst))

	end := c.teardowns.begin("a")
	c.RecordFailure(ctx, inst)
	assert.Empty(t, rec.all)
	end()
	c.RecordFailure(ctx, inst)
	assert.Len(t, rec.all, 1)
	assert.True(t, bounded, "a runner that hangs must not keep the instance from being withdrawn")
}

// An instance already on its way out, or one Docker can't be asked about,
// gets no event: neither says how it ended.
func TestRecordFailure_NothingWithoutAReason(t *testing.T) {
	for name, tc := range map[string]struct {
		status types.InstanceStatus
		err    error
	}{
		"terminating":    {status: types.InstanceStatusTerminating},
		"docker refuses": {status: types.InstanceStatusRunning, err: errors.New("Cannot connect to the Docker daemon")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, tr, c := setupTestController(t)
			mgr := manager.NewTestRunnerManager(nil)
			var bounded bool
			mgr.SetDockerRunner(endedRunner{tr, &bounded, tc.err})
			mgr.SetProcessRunner(endedRunner{tr, &bounded, tc.err})
			c.runnerManager = mgr
			rec := &seenEvents{}
			c.events = rec
			now := time.Now()
			inst := &types.Instance{ID: "a", Name: "a", Namespace: "default", Status: tc.status, ContainerEverCreatedAt: &now}
			require.NoError(t, st.CreateInstance(ctx, inst))
			c.RecordFailure(ctx, inst)
			assert.Empty(t, rec.all)
			assert.Equal(t, tc.err != nil, bounded, "whether the runner was asked")
		})
	}
}

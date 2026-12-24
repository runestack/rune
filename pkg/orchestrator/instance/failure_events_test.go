package instance

import (
	"context"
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
}

func (r endedRunner) ExitCode(ctx context.Context, _ *types.Instance) (int, bool, error) {
	_, *r.bounded = ctx.Deadline()
	return 3, true, nil
}

// Whoever tears the instance down records the reason first, and stopping the
// container can look like a crash.
func TestRecordFailure_NotWhileItIsTornDown(t *testing.T) {
	ctx, st, tr, c := setupTestController(t)
	mgr := manager.NewTestRunnerManager(nil)
	var bounded bool
	mgr.SetDockerRunner(endedRunner{tr, &bounded})
	mgr.SetProcessRunner(endedRunner{tr, &bounded})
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

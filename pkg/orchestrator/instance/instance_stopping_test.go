package instance

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A container that ended is broken only if nothing in runed stopped it. A stop
// of one that never became Running leaves its record as it was: only the
// teardown in progress tells.
func TestClassify_AContainerBeingStoppedIsNotBroken(t *testing.T) {
	ctx, st, tr, c, _, insts := setupDrainFixture(t, 1, time.Millisecond)
	svc, err := st.GetService(ctx, "default", insts[0].ServiceName)
	require.NoError(t, err)
	inst := insts[0]
	inst.Status = types.InstanceStatusStarting
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	copied := *inst

	var during CompatVerdict
	tr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
		tr.StatusResults[inst.ID] = types.InstanceStatusStopped
		during = c.ClassifyInstance(ctx, &copied, svc)
		return nil
	}
	require.NoError(t, c.StopInstance(ctx, inst))
	assert.Equal(t, CompatStopping, during.Class, during.Reason)

	// The same container, ended by itself, is.
	tr.StatusResults[inst.ID] = types.InstanceStatusStopped
	fresh, err := st.GetInstanceByID(ctx, "default", inst.ID)
	require.NoError(t, err)
	assert.Equal(t, CompatBroken, c.ClassifyInstance(ctx, fresh, svc).Class)
}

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

// The record can have changed since the caller read it without anybody
// stopping the container, as when its readiness turned Starting to Running.
func TestClassify_AContainerThatEndedAfterBecomingReadyIsBroken(t *testing.T) {
	ctx, st, tr, c, _, insts := setupDrainFixture(t, 1, time.Millisecond)
	svc, err := st.GetService(ctx, "default", insts[0].ServiceName)
	require.NoError(t, err)
	copied := *insts[0]
	copied.Status = types.InstanceStatusStarting
	tr.StatusResults[copied.ID] = types.InstanceStatusStopped
	assert.Equal(t, CompatBroken, c.ClassifyInstance(ctx, &copied, svc).Class)
}

// A stop that has finished left the record Stopped: the pass leaves it out. One
// that was Stopped already when read is replaced.
func TestClassify_AContainerStoppedMeanwhileDropsOut(t *testing.T) {
	ctx, st, tr, c, _, insts := setupDrainFixture(t, 1, time.Millisecond)
	svc, err := st.GetService(ctx, "default", insts[0].ServiceName)
	require.NoError(t, err)
	copied := *insts[0]
	stopped := *insts[0]
	stopped.Status = types.InstanceStatusStopped
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", stopped.ID, &stopped))
	tr.StatusResults[copied.ID] = types.InstanceStatusStopped
	assert.Equal(t, CompatGone, c.ClassifyInstance(ctx, &copied, svc).Class)
	assert.Equal(t, CompatBroken, c.ClassifyInstance(ctx, &stopped, svc).Class)
}

// A record that has another container since the caller read it was replaced
// meanwhile: the ended container is not the slot's any more.
func TestClassify_AReplacedContainerDropsOut(t *testing.T) {
	ctx, st, tr, c, _, insts := setupDrainFixture(t, 1, time.Millisecond)
	svc, err := st.GetService(ctx, "default", insts[0].ServiceName)
	require.NoError(t, err)
	copied := *insts[0]
	replaced := *insts[0]
	replaced.ContainerID = "another"
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", replaced.ID, &replaced))
	tr.StatusResults[copied.ID] = types.InstanceStatusStopped
	assert.Equal(t, CompatGone, c.ClassifyInstance(ctx, &copied, svc).Class)
}

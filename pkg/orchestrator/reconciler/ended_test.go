package reconciler

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// endedFixture has two replicas: api-0 old and healthy, api-1 newer, whose
// container has just ended with code 0, before any pass saw it.
func endedFixture(t *testing.T) (context.Context, *store.TestStore, *exitRunner, *Reconciler, *types.Service, *recordingEventLog) {
	t.Helper()
	ctx, st, tr, r := updateFixture(t)
	rn := &exitRunner{TestRunner: tr, codes: map[string]int{}, errs: map[string]error{}}
	events := &recordingEventLog{}
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(rn)
	rm.SetProcessRunner(rn)
	r.instanceController = instancectl.NewController(st, rm, log.NewTestLogger(), instancectl.WithEventLog(events))
	svc := updateSvc(t, ctx, st, 2, 1)
	noDrain := 0
	svc.DrainSeconds = &noDrain
	svc.Health = &types.HealthCheck{Readiness: &types.Probe{Type: "tcp", Port: 8080}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	seedInstance(t, ctx, st, tr, svc, "api-0", 1, time.Hour)
	seedInstance(t, ctx, st, tr, svc, "api-1", 1, time.Minute)
	rn.codes["api-1"] = 0
	return ctx, st, rn, r, svc, events
}

func noPause(t *testing.T, ctx context.Context, st *store.TestStore, svc *types.Service) {
	t.Helper()
	var all []types.Instance
	require.NoError(t, st.List(ctx, types.ResourceTypeInstance, "default", &all))
	for _, inst := range all {
		assert.True(t, instancectl.RestartAt(svc, &inst).IsZero(), "%s waits", inst.Name)
	}
}

// The planner must see the ended one as broken: taken for serving, it was
// retired in place of the healthy one, and nothing ran until a pause ended.
func TestReconcile_AScaleDownRemovesTheEndedReplica(t *testing.T) {
	ctx, st, _, r, svc, _ := endedFixture(t)
	svc.Scale = 1
	svc.Metadata.Generation++
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	live := liveInstances(t, ctx, st)
	require.Len(t, live, 1)
	assert.Equal(t, "api-0", live[0].ID, "the healthy one stays")
	noPause(t, ctx, st, svc)
}

// Nor may an update count it as serving: it would retire the only replica
// that serves, below what the update allows.
func TestReconcile_AnUpdateDoesntCountTheEndedReplica(t *testing.T) {
	ctx, st, rn, r, svc, _ := endedFixture(t)
	floor := 1
	svc.UpdateStrategy = &types.UpdateStrategy{MinServing: &floor}
	svc.Image = "app:v2"
	svc.Metadata.Generation++
	svc.Metadata.TemplateGeneration = svc.Metadata.Generation
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for range 3 {
		require.NoError(t, r.reconcileService(ctx, svc))
		serving := 0
		for _, inst := range liveInstances(t, ctx, st) {
			if status, err := rn.Status(ctx, &inst); err == nil && status == types.InstanceStatusRunning &&
				inst.Status == types.InstanceStatusRunning && inst.IsReady() {
				serving++
			}
		}
		assert.GreaterOrEqual(t, serving, floor, "fewer serving than the update allows")
	}
	assert.NotNil(t, holder(t, ctx, st, "api-0"), "the healthy one was retired")
	noPause(t, ctx, st, svc)
}

// A container that was created but never started, as when runed is killed
// between the two, hasn't crashed: no event, pause or streak. Docker reports it
// stopped, with no exit.
func TestReconcile_ANeverStartedContainerIsNoCrash(t *testing.T) {
	ctx, st, rn, r, svc, events := endedFixture(t)
	delete(rn.codes, "api-1")
	inst, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	inst.Status, inst.ContainerEverCreatedAt = types.InstanceStatusPending, nil
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	rn.StatusResults["api-1"] = types.InstanceStatusStopped
	for range 2 {
		_ = r.reconcileService(ctx, svc)
	}
	assert.Empty(t, events.failures())
	noPause(t, ctx, st, svc)
	for _, inst := range liveInstances(t, ctx, st) {
		assert.Zero(t, streak(&inst), inst.Name)
	}
	assert.Len(t, rn.CreatedInstances, 3, "not replaced")
	assert.Contains(t, rn.RemovedInstances, "api-1")
}

// stuckRunner can neither stop nor remove a container.
type stuckRunner struct{ *exitRunner }

func (stuckRunner) Stop(context.Context, *types.Instance, time.Duration) error {
	return errors.New("daemon busy")
}

func (stuckRunner) Remove(context.Context, *types.Instance, bool) error {
	return errors.New("daemon busy")
}

// A container can also end after the pass classified it, and only be found
// ended when the pass updates it in place. If it can't be stopped then, it may
// still run: its record stays, and nothing starts beside it.
func TestReconcile_EndingBeforeTheUpdateKeepsWhatMayRun(t *testing.T) {
	ctx, st, rn, r, svc, _ := endedFixture(t)
	inst, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	inst.ContainerEverCreatedAt = nil // no exit to record: it is retired
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	useRunner(r, st, stuckRunner{rn})

	err = r.reconcileExistingInstance(ctx, svc, inst)
	assert.ErrorContains(t, err, "an old container may still be running")
	left, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	assert.Equal(t, types.InstanceStatusTerminating, left.Status)
}

// When the runner gives no answer for one instance, the pass changes none, but
// still finishes the teardowns abandoned mid-flight, also of those listed after
// the silent one.
func TestReconcile_ASilentInstanceLeavesTheOthersToBeReaped(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	stuck, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	stuck.Status = types.InstanceStatusTerminating
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", stuck.ID, stuck))
	sr.noAnswer, sr.mute = errors.New("daemon busy"), "api-0"
	data, err := r.getServiceInstances(ctx, svc)
	require.NoError(t, err)
	slices.SortFunc(data.Instances, func(a, b types.Instance) int { return strings.Compare(a.Name, b.Name) })
	require.Equal(t, "api-0", data.Instances[0].Name, "the silent one first")

	assert.Error(t, r.ensureStatelessInstances(ctx, svc, data, false))
	assert.Contains(t, sr.RemovedInstances, "api-1", "reaped, though listed after the silent one")
	assert.Len(t, data.Instances, 3)
}

// A record that a teardown has removed since the pass read it is left out: it
// neither holds a slot nor counts as serving in the update's status.
func TestReconcile_ARecordGoneMeanwhileIsLeftOut(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		ctx, st, rn, r, svc, _ := endedFixture(t)
		data, err := r.getServiceInstances(ctx, svc)
		require.NoError(t, err)
		require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-1"))
		_ = r.ensureStatelessInstances(ctx, svc, data, false)
		assert.Len(t, rn.CreatedInstances, 3, "its slot isn't filled")
		assert.NotContains(t, rn.RemovedInstances, "api-1", "torn down again")
	})
	t.Run("status", func(t *testing.T) {
		ctx, st, _, r, svc, _ := endedFixture(t)
		svc.Image = "app:v2"
		svc.Metadata.Generation++
		svc.Metadata.TemplateGeneration = svc.Metadata.Generation
		require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
		data, err := r.getServiceInstances(ctx, svc)
		require.NoError(t, err)
		require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-1"))
		upd, _ := r.computeUpdateStatus(ctx, svc, data)
		require.NotNil(t, upd)
		assert.Equal(t, 1, upd.Outdated)
		assert.Equal(t, 1, upd.Available)
	})
}

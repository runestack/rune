package reconciler

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleRunner finds fault with the instances whose IDs are in stale.
type staleRunner struct {
	*runner.TestRunner
	stale map[string]string
	err   error
	// stuck makes every container impossible to stop or remove.
	stuck bool
	// unremovable lets them stop, but not be removed.
	unremovable bool
	// noAnswer is what it says when asked how a container is.
	noAnswer error
	// mute is the only container it doesn't answer for, "" for all.
	mute string
	// gone is what the runner says once somebody else has removed them.
	gone bool
	// stops counts the attempts to stop one.
	stops int
	// onList runs before the containers are listed.
	onList func() error
	// onStatus runs before it says how a container is.
	onStatus func(id string)
}

func (r *staleRunner) Stop(ctx context.Context, inst *types.Instance, d time.Duration) error {
	r.stops++
	if r.gone {
		delete(r.Instances, inst.ID) // no longer listed either
		return fmt.Errorf("stop: %w", errdefs.ErrNotFound)
	}
	if r.stuck {
		return errors.New("daemon busy")
	}
	return r.TestRunner.Stop(ctx, inst, d)
}

func (r *staleRunner) Remove(ctx context.Context, inst *types.Instance, force bool) error {
	if r.gone {
		return fmt.Errorf("remove: %w", errdefs.ErrNotFound)
	}
	if r.stuck || r.unremovable {
		return errors.New("daemon busy")
	}
	return r.TestRunner.Remove(ctx, inst, force)
}

func (r *staleRunner) Status(ctx context.Context, inst *types.Instance) (types.InstanceStatus, error) {
	if r.onStatus != nil {
		r.onStatus(inst.ID)
	}
	if r.noAnswer != nil && (r.mute == "" || r.mute == inst.ID) {
		return "", r.noAnswer
	}
	if _, ok := r.Instances[inst.ID]; !ok && r.gone {
		return "", fmt.Errorf("inspect: %w", errdefs.ErrNotFound)
	}
	return r.TestRunner.Status(ctx, inst)
}

func (r *staleRunner) List(ctx context.Context, namespace string) ([]*types.Instance, error) {
	if r.onList != nil {
		if err := r.onList(); err != nil {
			return nil, err
		}
	}
	return r.TestRunner.List(ctx, namespace)
}

// stopped makes a container look stopped however it is asked for.
func (r *staleRunner) stopped(id string) {
	r.StatusResults[id] = types.InstanceStatusStopped
	r.Instances[id].Status = types.InstanceStatusStopped
}

func (r *staleRunner) StaleSettings(_ context.Context, inst *types.Instance) (string, error) {
	return r.stale[inst.ID], r.err
}

// useRunner rebuilds r's instance controller over another runner.
func useRunner(r *Reconciler, st store.Store, rn runner.Runner, opts ...instancectl.Option) {
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(rn)
	rm.SetProcessRunner(rn)
	r.instanceController = instancectl.NewController(st, rm, log.NewTestLogger(), opts...)
}

// repairFixture is a service of three stale instances, with the runner that
// says so.
func repairFixture(t *testing.T, stateful bool) (context.Context, *store.TestStore, *staleRunner, *Reconciler, *types.Service) {
	t.Helper()
	ctx, st, tr, r := updateFixture(t)
	sr := &staleRunner{TestRunner: tr, stale: map[string]string{}}
	useRunner(r, st, sr)
	svc := updateSvc(t, ctx, st, 3, 1)
	if stateful {
		svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}}}
		require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	}
	for i := range 3 {
		inst := seedInstance(t, ctx, st, tr, svc, generateInstanceName(svc, i), 1, time.Minute)
		if stateful {
			vol := "data-" + inst.Name
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol, &types.Volume{
				ID: vol, Name: vol, Namespace: "default", Handle: "/v/" + inst.Name, Status: types.VolumeStatusBound}))
			inst.Metadata.VolumeMounts = []types.ResolvedVolumeMount{{Name: "data", VolumeName: vol, VolumeNamespace: "default"}}
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
		}
		sr.stale[inst.ID] = "no DNS"
	}
	return ctx, st, sr, r, svc
}

// settle makes every instance the reconciler created serve.
func settle(t *testing.T, ctx context.Context, st *store.TestStore, sr *staleRunner) {
	t.Helper()
	for _, inst := range liveInstances(t, ctx, st) {
		if _, seeded := sr.stale[inst.ID]; seeded {
			continue
		}
		past := time.Now().Add(-time.Minute)
		inst.Status, inst.LastTransitionAt = types.InstanceStatusRunning, &past
		sr.StatusResults[inst.ID] = types.InstanceStatusRunning
		require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
	}
}

func staleLeft(t *testing.T, ctx context.Context, st *store.TestStore, sr *staleRunner) (n int) {
	t.Helper()
	for _, inst := range liveInstances(t, ctx, st) {
		if sr.stale[inst.ID] != "" {
			n++
		}
	}
	return n
}

// Containers created without DNS before an upgrade are replaced with nobody
// asking: one per pass, none while the last one isn't serving, and the
// replacements are left alone. The update strategy makes no difference.
func TestReconcile_ReplacesStaleInstancesOneAtATime(t *testing.T) {
	for name, tc := range map[string]struct {
		stateful bool
		update   *types.UpdateStrategy
	}{
		"stateless": {},
		"recreate":  {update: &types.UpdateStrategy{Type: types.UpdateRecreate}},
		"stateful":  {stateful: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, tc.stateful)
			svc.UpdateStrategy = tc.update
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			events := &recordingEventLog{}
			r.SetEventLog(events)

			for left := 2; left >= 0; left-- {
				require.NoError(t, r.reconcileService(ctx, svc))
				assert.Equal(t, left, staleLeft(t, ctx, st, sr))
				assert.Len(t, liveInstances(t, ctx, st), 3)
				require.NoError(t, r.reconcileService(ctx, svc))
				assert.Equal(t, left, staleLeft(t, ctx, st, sr), "the replacement isn't serving yet")
				settle(t, ctx, st, sr)
			}
			before := liveInstances(t, ctx, st)
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.ElementsMatch(t, instanceIDs(before), instanceIDs(liveInstances(t, ctx, st)))
			assert.Equal(t, 3, events.countOf(eventInstanceRetired))
			assert.Len(t, r.healthController.(*health.FakeController).RemovedInstanceIDs(), 3)
			assert.Contains(t, events.messageFor(eventInstanceRetired), "no DNS")
			for _, inst := range before {
				assert.Equal(t, types.ImagePullMissing, inst.Metadata.ImagePull, "a repair must not need the registry")
				if tc.stateful {
					assert.Equal(t, generateInstanceName(svc, inst.Ordinal), inst.Name, "seeded ones had no slot recorded")
				}
			}
		})
	}
}

func instanceIDs(insts []types.Instance) (ids []string) {
	for _, i := range insts {
		ids = append(ids, i.ID)
	}
	return ids
}

// An instance that cannot be replaced yet keeps running.
func TestReconcile_HoldsStaleInstancesWhileDependenciesAreNotReady(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		ctx, st, sr, r, svc := repairFixture(t, stateful)
		svc.Dependencies = []types.DependencyRef{{Service: "absent", Namespace: "default"}}
		require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
		require.NoError(t, r.reconcileService(ctx, svc))
		assert.Equal(t, 3, staleLeft(t, ctx, st, sr), "stateful=%v", stateful)
	}
}

// Not being able to tell is no reason to replace anything.
func TestReconcile_AFailedSettingsCheckReplacesNothing(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, &staleRunner{TestRunner: tr, err: errors.New("daemon busy")})
	svc := updateSvc(t, ctx, st, 1, 1)
	seedInstance(t, ctx, st, tr, svc, "api-a", 1, time.Minute)
	require.NoError(t, r.reconcileService(ctx, svc))

	got, err := st.GetInstanceByID(ctx, "default", "api-a")
	require.NoError(t, err)
	assert.Equal(t, types.InstanceStatusRunning, got.Status)
}

func TestTakeStale(t *testing.T) {
	const ok, stale, outdated = instancectl.CompatOK, instancectl.CompatStale, instancectl.CompatOutdated
	up := func(c instancectl.CompatClass) instanceView {
		return instanceView{Class: c, Started: true, Running: true, Ready: true, Available: true}
	}
	starting := func(c instancectl.CompatClass) instanceView { return instanceView{Class: c, Started: true} }
	for _, tc := range []struct {
		name  string
		views []instanceView
		pick  int // -1 for none
	}{
		{"all stale", []instanceView{up(stale), up(stale), up(stale)}, 0},
		{"none stale", []instanceView{up(ok)}, -1},
		{"an unready one goes first", []instanceView{up(stale), up(stale), starting(stale)}, 2},
		{"unready ones don't block each other", []instanceView{up(stale), starting(stale), starting(stale)}, 1},
		{"a replacement isn't ready", []instanceView{starting(ok), up(stale), up(stale)}, -1},
		{"a replacement may be waiting for an unready one", []instanceView{starting(ok), up(stale), starting(stale)}, 2},
		{"a replacement did not start", []instanceView{{Class: ok}, up(stale), starting(stale)}, -1},
		{"one is leaving", []instanceView{up(stale), {Class: stale, Terminating: true}}, -1},
		{"an update is under way", []instanceView{up(stale), up(outdated)}, -1},
		{"an update may be waiting for an unready one", []instanceView{starting(stale), up(outdated)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := takeStale(tc.views)
			if tc.pick < 0 {
				assert.Nil(t, got)
			} else {
				assert.Same(t, &tc.views[tc.pick], got)
			}
			for _, v := range tc.views {
				assert.NotEqual(t, stale, v.Class, "the planner doesn't know this class")
			}
		})
	}
}

// The members of a cluster may all be unready because they cannot look each
// other up. The first replacement then waits for the others to be replaced.
func TestReconcile_ReplacesStaleInstancesThatWaitForEachOther(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		ctx, st, sr, r, svc := repairFixture(t, stateful)
		svc.Health = &types.HealthCheck{Readiness: &types.Probe{Type: "http", Path: "/", Port: 8080}}
		require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
		for _, inst := range liveInstances(t, ctx, st) {
			inst.Status = types.InstanceStatusStarting
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
		}
		for left := 2; left >= 0; left-- {
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Equal(t, left, staleLeft(t, ctx, st, sr), "stateful=%v", stateful)
		}
	}
}

// One that could not be created again keeps running.
func TestReconcile_KeepsAStaleInstanceWhoseSecretIsGone(t *testing.T) {
	for name, use := range map[string]func(*types.Service){
		"envFrom": func(s *types.Service) { s.EnvFrom = []types.EnvFromSource{{SecretName: "gone", Namespace: "default"}} },
		"mount":   func(s *types.Service) { s.SecretMounts = []types.SecretMount{{Name: "gone", MountPath: "/s"}} },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, false)
			use(svc)
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Equal(t, 3, staleLeft(t, ctx, st, sr))
		})
	}
}

// A pass that creates an instance replaces none as well: that would be two
// missing at once.
func TestReconcile_FillsAnEmptySlotBeforeRepairing(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-0"))
	delete(sr.Instances, "api-0")

	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Len(t, liveInstances(t, ctx, st), 3)
	assert.Equal(t, 2, staleLeft(t, ctx, st, sr))
}

// Scaling down removes no instance that stays, so one can be repaired in the
// same pass.
func TestReconcile_ScaleDownThenRepair(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	svc.Scale = 2
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))

	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Len(t, liveInstances(t, ctx, st), 2)
	assert.Equal(t, 1, staleLeft(t, ctx, st, sr))
}

func TestReconcile_FillsAMissingInstanceBeforeRepairing(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	gone, err := st.GetInstanceByID(ctx, "default", "api-0")
	require.NoError(t, err)
	gone.Status = types.InstanceStatusDeleted
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", gone.ID, gone))

	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Len(t, liveInstances(t, ctx, st), 3)
	assert.Equal(t, 2, staleLeft(t, ctx, st, sr))
}

func TestReconcile_ARepairKeepsImagePullNever(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	svc.ImagePull = types.ImagePullNever
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	require.NoError(t, r.reconcileService(ctx, svc))
	require.Len(t, sr.CreatedInstances, 4)
	assert.Equal(t, types.ImagePullNever, sr.CreatedInstances[3].Metadata.ImagePull)
}

// During an update a stale instance already runs the new template, so it
// counts towards the update's progress.
func TestComputeUpdateStatus_CountsStaleAsUpdated(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, &staleRunner{TestRunner: tr, stale: map[string]string{"api-new": "no DNS"}})
	svc := updateSvc(t, ctx, st, 2, 2)
	fresh := seedInstance(t, ctx, st, tr, svc, "api-new", 2, time.Minute)
	old := seedInstance(t, ctx, st, tr, svc, "api-old", 1, time.Minute)

	upd, _ := r.computeUpdateStatus(ctx, svc, &ServiceInstanceData{Instances: []types.Instance{*fresh, *old}})
	require.NotNil(t, upd)
	assert.Equal(t, 1, upd.Updated)
	assert.Equal(t, 1, upd.Outdated)
	assert.Equal(t, planUpdate(updateInput{Scale: 2, Params: svc.ResolveUpdateParams(), Now: time.Now(), Instances: []instanceView{
		newInstanceView(fresh, instancectl.CompatOK, 0, time.Now()), newInstanceView(old, instancectl.CompatOutdated, 0, time.Now()),
	}}).Reason, upd.Message, "must describe what the reconciler does")
}

// slotsOf counts the instances that hold a slot, by name.
func slotsOf(t *testing.T, ctx context.Context, st *store.TestStore) map[string]int {
	t.Helper()
	slots := map[string]int{}
	for _, inst := range liveInstances(t, ctx, st) {
		if inst.CountsTowardScale() { // not one preserved after a failure
			slots[inst.Name]++
		}
	}
	return slots
}

// leave marks an instance as being torn down.
func leave(t *testing.T, ctx context.Context, st *store.TestStore, id string) *types.Instance {
	t.Helper()
	inst, err := st.GetInstanceByID(ctx, "default", id)
	require.NoError(t, err)
	inst.Status, inst.UpdatedAt = types.InstanceStatusTerminating, time.Now()
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	return inst
}

// runed can be killed in the middle of a repair. The old instance is then
// marked as leaving, and nothing but the next runed will finish the job. How
// long ago that was, and how long a drain may take, makes no difference.
func TestReconcile_FinishesAnAbandonedTeardown(t *testing.T) {
	for _, stateful := range []bool{true, false} {
		for name, tc := range map[string]struct {
			container types.InstanceStatus
			stale     string
		}{
			"running, stale": {types.InstanceStatusRunning, "no DNS"},
			"running":        {types.InstanceStatusRunning, ""},
			"stopped":        {types.InstanceStatusStopped, "no DNS"},
			"killed":         {types.InstanceStatusFailed, "no DNS"},
		} {
			t.Run(fmt.Sprintf("stateful=%v/%s", stateful, name), func(t *testing.T) {
				ctx, st, sr, r, svc := repairFixture(t, stateful)
				hour := 3600
				svc.DrainSeconds = &hour
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
				leave(t, ctx, st, "api-1")
				sr.StatusResults["api-1"] = tc.container
				for id := range sr.stale {
					sr.stale[id] = tc.stale
				}

				require.NoError(t, r.reconcileService(ctx, svc))
				old, err := st.GetInstanceByID(ctx, "default", "api-1")
				require.NoError(t, err)
				assert.Equal(t, types.InstanceStatusDeleted, old.Status)
				assert.Contains(t, sr.RemovedInstances, "api-1")
				assert.Contains(t, r.healthController.(*health.FakeController).RemovedInstanceIDs(), "api-1")
				assert.Len(t, sr.CreatedInstances, 4, "only the one that was leaving is created again")
				assert.Len(t, liveInstances(t, ctx, st), 3)
				if stateful {
					assert.Equal(t, map[string]int{"api-0": 1, "api-1": 1, "api-2": 1}, slotsOf(t, ctx, st))
				}
			})
		}
	}
}

// Restarts run outside the reconciler, so it can see a teardown that is still
// going on, however long it takes. Finishing that one too would start two
// containers on one volume.
func TestReconcile_LeavesARunningTeardownAlone(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	inst, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	sr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
		sr.StopFunc = nil
		old := leave(t, ctx, st, "api-1")
		old.UpdatedAt = time.Now().Add(-2 * time.Hour)
		require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", old.ID, old))
		require.NoError(t, r.reconcileService(ctx, svc))
		assert.Empty(t, sr.RemovedInstances)
		assert.Len(t, sr.CreatedInstances, 3)
		assert.Contains(t, r.repairs.held["default/api"]["api-1"], "its teardown has not finished")
		assert.Contains(t, r.repairs.held["default/api"]["api-0"], "not all other instances")
		sr.stopped("api-1")
		return nil
	}
	ic := r.instanceController.(*instancectl.Controller)
	require.NoError(t, ic.RestartInstance(ctx, inst, instancectl.RestartReasonHealthCheckFailure))
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, map[string]int{"api-0": 1, "api-1": 1, "api-2": 1}, slotsOf(t, ctx, st))
}

// The reverse: a restart that comes while the reconciler finishes a teardown.
func TestReconcile_ARestartDoesNotJoinATeardown(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	inst := leave(t, ctx, st, "api-1")
	ic := r.instanceController.(*instancectl.Controller)
	sr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
		sr.StopFunc = nil
		return ic.RestartInstance(ctx, inst, instancectl.RestartReasonHealthCheckFailure)
	}
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, map[string]int{"api-0": 1, "api-1": 1, "api-2": 1}, slotsOf(t, ctx, st))
	assert.Len(t, sr.CreatedInstances, 4)
}

// While the old container may still run, nothing else gets its volume.
func TestReconcile_KeepsTheSlotUntilTheOldContainerIsGone(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	leave(t, ctx, st, "api-1")
	sr.stuck = true
	require.NoError(t, r.reconcileService(ctx, svc))
	before, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	assert.Contains(t, before.StatusMessage, "can be neither stopped nor removed")
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Len(t, sr.CreatedInstances, 3)
	after, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	assert.Equal(t, before, after, "a write would start the next try at once, for as long as Docker is stuck")

	sr.stuck = false
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Len(t, sr.CreatedInstances, 4, "the next pass tries again")
	assert.Equal(t, map[string]int{"api-0": 1, "api-1": 1, "api-2": 1}, slotsOf(t, ctx, st))
}

// A stateless service doesn't wait for its abandoned containers to stop.
func TestReconcile_ReplacesBeforeFinishingAStatelessTeardown(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	leave(t, ctx, st, "api-1")
	sr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
		assert.Len(t, sr.CreatedInstances, 4)
		return nil
	}
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Contains(t, sr.RemovedInstances, "api-1")
}

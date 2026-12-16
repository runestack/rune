package reconciler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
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
}

func (r *staleRunner) StaleSettings(_ context.Context, inst *types.Instance) (string, error) {
	return r.stale[inst.ID], r.err
}

// useRunner rebuilds r's instance controller over another runner.
func useRunner(r *Reconciler, st store.Store, rn runner.Runner) {
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(rn)
	rm.SetProcessRunner(rn)
	r.instanceController = instancectl.NewController(st, rm, log.NewTestLogger())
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
	const ok, stale, outdated, broken = instancectl.CompatOK, instancectl.CompatStale, instancectl.CompatOutdated, instancectl.CompatBroken
	up := func(c instancectl.CompatClass) instanceView {
		return instanceView{Class: c, Running: true, Ready: true, Available: true}
	}
	down := func(c instancectl.CompatClass) instanceView { return instanceView{Class: c, Running: true} }
	leaving := instanceView{Class: stale, Terminating: true}
	for _, tc := range []struct {
		name  string
		scale int
		views []instanceView
		pick  int // -1 for none
	}{
		{"all stale", 3, []instanceView{up(stale), up(stale), up(stale)}, 0},
		{"none stale", 1, []instanceView{up(ok)}, -1},
		{"one not serving goes first", 3, []instanceView{up(stale), up(stale), down(stale)}, 2},
		{"several not serving don't block each other", 3, []instanceView{up(stale), down(stale), down(stale)}, 1},
		{"a replacement isn't ready", 3, []instanceView{down(ok), up(stale), up(stale)}, -1},
		{"a replacement may be waiting for an unready one", 3, []instanceView{down(ok), up(stale), down(stale)}, 2},
		{"a replacement isn't running", 3, []instanceView{{Class: ok}, up(stale), down(stale)}, -1},
		{"one is missing", 3, []instanceView{up(stale), up(stale)}, -1},
		{"one too many", 1, []instanceView{up(stale), up(stale)}, -1},
		{"one is leaving", 2, []instanceView{up(stale), leaving}, -1},
		{"an update is under way", 2, []instanceView{up(stale), up(outdated)}, -1},
		{"a repair is under way", 2, []instanceView{up(stale), up(broken)}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := takeStale(tc.views, tc.scale)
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

// A repair is not an update: it must not report progress, let alone a stall.
func TestComputeUpdateStatus_IgnoresStaleInstances(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, &staleRunner{TestRunner: tr, stale: map[string]string{"api-a": "no DNS"}})
	svc := updateSvc(t, ctx, st, 1, 1)
	inst := seedInstance(t, ctx, st, tr, svc, "api-a", 1, time.Minute)
	svc.Update = &types.UpdateStatus{TemplateGeneration: 1, StartedAt: time.Now().Add(-time.Hour), LastProgressAt: time.Now().Add(-time.Hour)}

	upd, stalled := r.computeUpdateStatus(ctx, svc, &ServiceInstanceData{Instances: []types.Instance{*inst}})
	assert.Nil(t, upd)
	assert.False(t, stalled)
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
}

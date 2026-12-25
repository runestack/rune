package reconciler

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// A new version is written while a start attempt of the old one runs, and
// that attempt fails. The new version must not be blamed for it.
func TestReconcile_AFailedAttemptOfAnOlderVersionDecidesNothing(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	events := &recordingEventLog{}
	useRunner(r, st, tr, instance.WithEventLog(events))
	v1 := updateSvc(t, ctx, st, 1, 1)
	v1.Args = []string{"-c", "old"}
	v1.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))

	tr.InitFunc = func(int, types.InitStep) (int, error) {
		var v2 types.Service
		require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "api", &v2, func() error {
			v2.InitSteps, v2.Args = nil, nil
			v2.Metadata.Generation, v2.Metadata.TemplateGeneration = 2, 2
			return nil
		}))
		return 7, nil
	}
	require.NoError(t, r.reconcileService(ctx, v1))

	svc, err := st.GetService(ctx, "default", "api")
	require.NoError(t, err)
	assert.NotEqual(t, types.ServiceStatusFailed, svc.Status, "the new version is blamed")
	insts := liveInstances(t, ctx, st)
	require.Len(t, insts, 1)
	first := insts[0]
	assert.NotEqual(t, types.InstanceStatusStalled, first.Status)
	assert.Zero(t, first.CreateAttempts, "the old version's attempt used up the new one's retries")
	var failed []types.Event
	for _, e := range events.events {
		if e.Level != types.EventLevelInfo {
			failed = append(failed, e)
		}
	}
	require.Len(t, failed, 1)
	assert.Equal(t, types.EventLevelWarn, failed[0].Level, "read as the new version's failure")
	assert.Equal(t, int64(1), failed[0].TemplateGeneration, "the generation the attempt started from")

	// The new version starts the same record at once, without the old args,
	// and isn't replaced again for being outdated.
	for range 3 {
		svc, err = st.GetService(ctx, "default", "api")
		require.NoError(t, err)
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	insts = liveInstances(t, ctx, st)
	require.Len(t, insts, 1)
	assert.Equal(t, first.ID, insts[0].ID, "replaced once more")
	assert.Equal(t, int64(2), insts[0].Metadata.ServiceGeneration)
	assert.Empty(t, insts[0].Metadata.Args, "kept the args the new version dropped")
	assert.NotEqual(t, types.ServiceStatusFailed, svc.Status)
	assert.Len(t, tr.InitCalls, 1, "the old version's init step ran again")
}

// writeVersion stores the next version of the service, changed by edit.
func writeVersion(t *testing.T, ctx context.Context, st *store.TestStore, edit func(*types.Service)) *types.Service {
	t.Helper()
	var next types.Service
	require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "api", &next, func() error {
		next.Metadata.Generation++
		next.Metadata.TemplateGeneration++
		edit(&next)
		return nil
	}))
	return &next
}

func onlyInstance(t *testing.T, ctx context.Context, st *store.TestStore) types.Instance {
	t.Helper()
	insts := liveInstances(t, ctx, st)
	require.Len(t, insts, 1)
	return insts[0]
}

// The most common order: a version fails to start, then its fix is cast. The
// fix is tried at once, whatever the backoff or Stalled of the old one said,
// with retries of its own; and once only, not again on every pass.
func TestReconcile_ANewVersionIsTriedAtOnce(t *testing.T) {
	for name, fail := range map[string]func(*types.Service, *runner.TestRunner){
		"init step": func(svc *types.Service, tr *runner.TestRunner) {
			svc.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
			tr.InitExitCode = 7
		},
		"missing secret": func(svc *types.Service, _ *runner.TestRunner) {
			svc.Env = map[string]string{"KEY": "{{secret:missing/k}}"}
		},
		"wrong image": func(_ *types.Service, tr *runner.TestRunner) {
			tr.ErrorToReturn = errors.New("No such image: app:typo")
		},
	} {
		for _, stalled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stalled=%v", name, stalled), func(t *testing.T) {
				ctx, st, tr, r := updateFixture(t)
				useRunner(r, st, tr)
				v1 := updateSvc(t, ctx, st, 1, 1)
				fail(v1, tr)
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
				require.NoError(t, r.reconcileService(ctx, v1))
				first := onlyInstance(t, ctx, st)
				require.Equal(t, 1, first.CreateAttempts)
				require.NotNil(t, first.NextCreateAttemptAt)
				if stalled {
					first.Status, first.CreateAttempts, first.NextCreateAttemptAt = types.InstanceStatusStalled, 6, nil
					require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", first.ID, &first))
				}

				// Still broken: the new version's own failure, counted from 0.
				v2 := writeVersion(t, ctx, st, func(*types.Service) {})
				for range 2 {
					require.NoError(t, r.reconcileService(ctx, v2))
				}
				got := onlyInstance(t, ctx, st)
				assert.Equal(t, first.ID, got.ID)
				assert.Equal(t, types.InstanceStatusFailed, got.Status)
				assert.Equal(t, 1, got.CreateAttempts, "tried once, at once")
				assert.Equal(t, int64(2), got.Metadata.ServiceGeneration)
			})
		}
	}
}

// The fix starts on the same record, which keeps nothing of the old attempt.
func TestReconcile_TheFixRunsAtOnce(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, tr)
	v1 := updateSvc(t, ctx, st, 1, 1)
	v1.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
	tr.InitExitCode = 7
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
	require.NoError(t, r.reconcileService(ctx, v1))
	require.NotEmpty(t, onlyInstance(t, ctx, st).InitStates)

	v2 := writeVersion(t, ctx, st, func(svc *types.Service) { svc.InitSteps = nil })
	require.NoError(t, r.updateServiceStatus(ctx, v2, nil))
	svc, err := st.GetService(ctx, "default", "api")
	require.NoError(t, err)
	assert.NotEqual(t, types.ServiceStatusFailed, svc.Status, "the old version's failure, before the new one is tried")

	require.NoError(t, r.reconcileService(ctx, v2))
	got := onlyInstance(t, ctx, st)
	assert.NotNil(t, got.ContainerEverCreatedAt, "it runs")
	assert.Empty(t, got.InitStates, "the old version's init step, shown as failed")
	assert.Empty(t, got.FailureReason)
	svc, err = st.GetService(ctx, "default", "api")
	require.NoError(t, err)
	assert.NotEqual(t, types.ServiceStatusFailed, svc.Status)
}

// An attempt that started from the old version fails wherever it fails.
// Once a newer version is stored, that is the old version's failure: a
// warning, not counted. A service of the same name made since is another one.
func TestReconcile_AnOutdatedPassFailsAsTheOldVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		fail     func(*types.Service, *runner.TestRunner)
		recreate bool
	}{
		"env": {fail: func(svc *types.Service, _ *runner.TestRunner) {
			svc.Env = map[string]string{"KEY": "{{secret:missing/k}}"}
		}},
		"create":            {fail: func(_ *types.Service, tr *runner.TestRunner) { tr.ErrorToReturn = errors.New("No such image") }},
		"service made anew": {fail: func(_ *types.Service, tr *runner.TestRunner) { tr.ErrorToReturn = errors.New("No such image") }, recreate: true},
		"secret mount missing": {fail: func(svc *types.Service, _ *runner.TestRunner) {
			svc.SecretMounts = []types.SecretMount{{Name: "s", MountPath: "/s", SecretName: "missing"}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, tr, r := updateFixture(t)
			events := &recordingEventLog{}
			useRunner(r, st, tr, instance.WithEventLog(events))
			v1 := updateSvc(t, ctx, st, 1, 1)
			snapshot := *v1
			meta := *v1.Metadata
			snapshot.Metadata = &meta
			tc.fail(&snapshot, tr)
			writeVersion(t, ctx, st, func(svc *types.Service) {
				if tc.recreate {
					svc.ID = "api-again"
				}
			})
			_, _ = r.instanceController.CreateInstance(ctx, &snapshot, "api-0", 0)

			got := onlyInstance(t, ctx, st)
			var failed []types.Event
			for _, e := range events.events {
				if e.Level != types.EventLevelInfo {
					failed = append(failed, e)
				}
			}
			require.Len(t, failed, 1)
			assert.Equal(t, int64(1), failed[0].TemplateGeneration)
			if tc.recreate {
				assert.Equal(t, types.EventLevelError, failed[0].Level)
				assert.Equal(t, 1, got.CreateAttempts)
				return
			}
			assert.Equal(t, types.EventLevelWarn, failed[0].Level)
			assert.Zero(t, got.CreateAttempts)
		})
	}
}

// What the service has moved on from isn't started any more: not the next
// init step, not the container.
func TestReconcile_AnOutdatedAttemptStopsAtTheNextStep(t *testing.T) {
	for _, steps := range []int{1, 2} {
		t.Run(fmt.Sprintf("steps=%d", steps), func(t *testing.T) {
			ctx, st, tr, r := updateFixture(t)
			useRunner(r, st, tr)
			v1 := updateSvc(t, ctx, st, 1, 1)
			for i := range steps {
				v1.InitSteps = append(v1.InitSteps, types.InitStep{Name: fmt.Sprintf("s%d", i), Image: "alpine", RestartPolicy: types.InitStepRestartNever})
			}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
			tr.InitFunc = func(int, types.InitStep) (int, error) {
				writeVersion(t, ctx, st, func(svc *types.Service) { svc.InitSteps = nil })
				return 0, nil
			}
			require.NoError(t, r.reconcileService(ctx, v1))
			assert.Len(t, tr.InitCalls, 1)
			assert.Empty(t, tr.CreatedInstances, "the old version's container")
			assert.Zero(t, onlyInstance(t, ctx, st).CreateAttempts)
		})
	}
}

// The pass that creates the replicas began before the new version was
// stored: the replicas after it don't run the old version's steps, which
// would hold up the new version for each of them.
func TestReconcile_NoOutdatedStepStartsForTheNextReplicas(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			noOutdatedStep(t, stateful)
		})
	}
}

func noOutdatedStep(t *testing.T, stateful bool) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, tr)
	v1 := updateSvc(t, ctx, st, 3, 1)
	v1.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
	if stateful {
		v1.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}}}
		for i := range 3 {
			vol, status := fmt.Sprintf("data-api-%d", i), types.VolumeStatusAvailable
			if i > 0 {
				status = types.VolumeStatusStalled // not ready, and waited for no longer
			}
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol, &types.Volume{
				ID: vol, Name: vol, Namespace: "default", Handle: "/v/" + vol, Status: status}))
		}
	}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
	tr.InitFunc = func(call int, _ types.InitStep) (int, error) {
		if call == 1 {
			writeVersion(t, ctx, st, func(svc *types.Service) { svc.InitSteps = nil })
		}
		return 0, nil
	}
	require.NoError(t, r.reconcileService(ctx, v1))
	assert.Len(t, tr.InitCalls, 1, "the old version's step ran for the next replicas")
	if !stateful {
		return
	}
	// Nor do they wait for their volumes.
	for _, inst := range liveInstances(t, ctx, st) {
		if inst.Name != "api-0" {
			assert.Contains(t, inst.StatusMessage, "newer version", inst.Name)
		}
	}
}

// v1 claimed a volume for an attempt that failed; v2 mounts none. The claim
// would keep the volume in use, for another service and for a delete.
func TestReconcile_ARetryReleasesAVolumeTheSpecDropped(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, tr)
	v1 := updateSvc(t, ctx, st, 1, 1)
	v1.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
	tr.InitExitCode = 7
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
	require.NoError(t, r.reconcileService(ctx, v1))
	first := onlyInstance(t, ctx, st)
	vol := &types.Volume{ID: "data", Name: "data", Namespace: "default", Handle: "/v/data",
		Status: types.VolumeStatusBound, BoundNode: "local", BoundClaim: "default/" + first.Name}
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data", vol))

	v2 := writeVersion(t, ctx, st, func(svc *types.Service) { svc.InitSteps = nil })
	require.NoError(t, r.reconcileService(ctx, v2))
	require.NoError(t, st.Get(ctx, types.ResourceTypeVolume, "default", "data", vol))
	assert.Empty(t, vol.BoundClaim)
	assert.Equal(t, types.VolumeStatusAvailable, vol.Status)
	var all []types.Instance
	require.NoError(t, st.ListAll(ctx, types.ResourceTypeInstance, &all))
	assert.Empty(t, types.VolumeUsers(*vol, all, ""), "another service would be refused it")
}

// The old attempt's container can't be removed: that is the new version's
// failure, with its backoff, or it would be tried again on every pass.
func TestReconcile_ALeftoverContainerThatStaysIsTheNewVersionsFailure(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, tr)
	v1 := updateSvc(t, ctx, st, 1, 1)
	v1.Env = map[string]string{"KEY": "{{secret:missing/k}}"}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
	require.NoError(t, r.reconcileService(ctx, v1))
	first := onlyInstance(t, ctx, st)
	first.ContainerID = "left-behind"
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", first.ID, &first))
	require.NoError(t, tr.Create(ctx, &first))

	v2 := writeVersion(t, ctx, st, func(svc *types.Service) { svc.Env = nil })
	tr.ErrorToReturn = errors.New("daemon busy")
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, v2))
	}
	got := onlyInstance(t, ctx, st)
	assert.Equal(t, int64(2), got.Metadata.ServiceGeneration)
	assert.Equal(t, 1, got.CreateAttempts, "once, then its backoff")
	assert.Equal(t, types.InstanceStatusFailed, got.Status)
}

// A runed that is stopping fails its attempts for that reason alone.
func TestRetryCreateInstance_NotCountedWhileStopping(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, tr)
	v1 := updateSvc(t, ctx, st, 1, 1)
	v1.Env = map[string]string{"KEY": "{{secret:missing/k}}"}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
	require.NoError(t, r.reconcileService(ctx, v1))
	first := onlyInstance(t, ctx, st)

	stopping, cancel := context.WithCancel(ctx)
	cancel()
	_ = r.instanceController.RetryCreateInstance(stopping, v1, &first)
	got := onlyInstance(t, ctx, st)
	assert.Equal(t, 1, got.CreateAttempts)
}

// Attempts of the old version that failed before the new one was written
// don't count against it either, however the attempts fail.
func TestReconcile_ANewVersionGetsRetriesOfItsOwn(t *testing.T) {
	for name, fail := range map[string]func(*types.Service, *runner.TestRunner){
		"init step": func(svc *types.Service, tr *runner.TestRunner) {
			svc.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
			tr.InitExitCode = 7
		},
		"missing secret": func(svc *types.Service, _ *runner.TestRunner) {
			svc.Env = map[string]string{"KEY": "{{secret:missing/k}}"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, tr, r := updateFixture(t)
			useRunner(r, st, tr)
			v1 := updateSvc(t, ctx, st, 1, 1)
			fail(v1, tr)
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
			require.NoError(t, r.reconcileService(ctx, v1))
			insts := liveInstances(t, ctx, st)
			require.Len(t, insts, 1)
			require.Equal(t, 1, insts[0].CreateAttempts)

			var v2 types.Service
			require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "api", &v2, func() error {
				v2.Metadata.Generation, v2.Metadata.TemplateGeneration = 2, 2
				return nil
			}))
			for want := 1; want <= 2; want++ {
				inst, err := st.GetInstanceByID(ctx, "default", insts[0].ID)
				require.NoError(t, err)
				if want > 1 {
					inst.NextCreateAttemptAt = nil // its backoff is over
					require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
				}
				require.NoError(t, r.reconcileService(ctx, &v2))
				got, err := st.GetInstanceByID(ctx, "default", inst.ID)
				require.NoError(t, err)
				assert.Equal(t, want, got.CreateAttempts, "the new version's failures, counted")
				assert.Equal(t, int64(2), got.Metadata.ServiceGeneration)
			}
		})
	}
}

// A runed that is stopping gives up on the attempt under way. The service
// keeps its status rather than showing that as its failure until the next
// start has tried again.
func TestReconcile_StoppingLeavesTheServiceStatus(t *testing.T) {
	ctx, st, tr, r := updateFixture(t)
	useRunner(r, st, tr)
	v1 := updateSvc(t, ctx, st, 1, 1)
	v1.InitSteps = []types.InitStep{{Name: "prepare", Image: "alpine", RestartPolicy: types.InitStepRestartNever}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "api", v1))
	stopping, stop := context.WithCancel(ctx)
	tr.InitFunc = func(int, types.InitStep) (int, error) {
		stop()
		return -1, context.Canceled
	}
	_ = r.reconcileService(stopping, v1)
	svc, err := st.GetService(ctx, "default", "api")
	require.NoError(t, err)
	assert.Equal(t, types.ServiceStatusRunning, svc.Status, svc.StatusMessage)
}

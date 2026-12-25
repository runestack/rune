package reconciler

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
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
				inst.NextCreateAttemptAt = nil // its backoff is over
				require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
				require.NoError(t, r.reconcileService(ctx, &v2))
				got, err := st.GetInstanceByID(ctx, "default", inst.ID)
				require.NoError(t, err)
				assert.Equal(t, want, got.CreateAttempts, "the new version's failures, counted")
				assert.Equal(t, int64(2), got.Metadata.ServiceGeneration)
			}
		})
	}
}

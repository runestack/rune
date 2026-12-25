package reconciler

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// exitRunner is a runner whose instances have ended with the given codes, or
// can't be looked up.
type exitRunner struct {
	*runner.TestRunner
	codes  map[string]int
	errs   map[string]error
	onStop func()
	// endOnCheck ends these with the given code once the pass has looked at
	// them and found them running.
	endOnCheck map[string]int
}

func (r *exitRunner) StaleSettings(_ context.Context, inst *types.Instance) (string, error) {
	if code, ok := r.endOnCheck[inst.ID]; ok {
		r.codes[inst.ID] = code
		delete(r.endOnCheck, inst.ID)
	}
	return "", nil
}

func (r *exitRunner) Status(ctx context.Context, inst *types.Instance) (types.InstanceStatus, error) {
	code, ended, err := r.ExitCode(ctx, inst)
	switch {
	case err != nil:
		return "", err
	case !ended:
		return r.TestRunner.Status(ctx, inst)
	case code != 0:
		return types.InstanceStatusFailed, nil
	}
	return types.InstanceStatusStopped, nil
}

func (r *exitRunner) ExitCode(_ context.Context, inst *types.Instance) (int, bool, error) {
	code, ended := r.codes[inst.ID]
	return code, ended, r.errs[inst.ID]
}

// Stop ends a container as a signal does.
func (r *exitRunner) Stop(ctx context.Context, inst *types.Instance, d time.Duration) error {
	if r.onStop != nil {
		r.onStop()
	}
	if _, ended := r.codes[inst.ID]; !ended {
		r.codes[inst.ID] = 137
	}
	return r.TestRunner.Stop(ctx, inst, d)
}

// List shows ended containers as Docker does, and none for one that is gone.
func (r *exitRunner) List(ctx context.Context, ns string) ([]*types.Instance, error) {
	all, err := r.TestRunner.List(ctx, ns)
	var out []*types.Instance
	for _, inst := range all {
		if r.errs[inst.ID] != nil {
			continue
		}
		if status, err := r.Status(ctx, inst); err == nil && status != types.InstanceStatusRunning {
			inst.Status = status
		}
		out = append(out, inst)
	}
	return out, err
}

func failureFixture(t *testing.T, stateful bool) (context.Context, *store.TestStore, *exitRunner, *Reconciler, *types.Service, *recordingEventLog) {
	t.Helper()
	ctx, st, sr, r, svc := repairFixture(t, stateful)
	rn := &exitRunner{TestRunner: sr.TestRunner, codes: map[string]int{}, errs: map[string]error{}}
	events := &recordingEventLog{}
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(rn)
	rm.SetProcessRunner(rn)
	r.instanceController = instancectl.NewController(st, rm, log.NewTestLogger(), instancectl.WithEventLog(events))
	noDrain := 0
	svc.DrainSeconds = &noDrain
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	return ctx, st, rn, r, svc, events
}

// failures lists the events that say why an instance was replaced.
func (l *recordingEventLog) failures() (out []types.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		switch e.Reason {
		case "InstanceCrashed", "InstanceLost", "HealthCheckFailed", "InstanceStoppedWhileDown":
			out = append(out, e)
		}
	}
	return out
}

func TestReconcile_RecordsWhyAnInstanceIsReplaced(t *testing.T) {
	code := func(c int32) *int32 { return &c }
	gone := fmt.Errorf("no container: %w", errdefs.ErrNotFound)
	for name, tc := range map[string]struct {
		setup  func(*exitRunner, *types.Service, *types.Instance)
		reason string // "" for no event
		exit   *int32
		keeps  bool // the instance isn't replaced
	}{
		"crashed":     {setup: func(r *exitRunner, _ *types.Service, _ *types.Instance) { r.codes["api-1"] = 3 }, reason: "InstanceCrashed", exit: code(3)},
		"ended":       {setup: func(r *exitRunner, _ *types.Service, _ *types.Instance) { r.codes["api-1"] = 0 }, reason: "InstanceCrashed", exit: code(0)},
		"code unread": {setup: func(r *exitRunner, _ *types.Service, _ *types.Instance) { r.codes["api-1"] = -1 }, reason: "InstanceCrashed"},
		"gone":        {setup: func(r *exitRunner, _ *types.Service, _ *types.Instance) { r.errs["api-1"] = gone }, reason: "InstanceLost"},
		"gone before its container was made": {setup: func(r *exitRunner, _ *types.Service, inst *types.Instance) {
			r.errs["api-1"], inst.ContainerEverCreatedAt = gone, nil
		}},
		"only its init step ended": {setup: func(r *exitRunner, _ *types.Service, inst *types.Instance) {
			r.codes["api-1"], inst.ContainerEverCreatedAt, inst.Status = 0, nil, types.InstanceStatusInitializing
		}},
		"runner can't tell": {setup: func(r *exitRunner, _ *types.Service, _ *types.Instance) { r.errs["api-1"] = errors.New("daemon down") }, keeps: true},
		"crashed on the old template, as excess": {setup: func(r *exitRunner, svc *types.Service, inst *types.Instance) {
			r.codes["api-1"] = 3
			inst.CreatedAt = inst.CreatedAt.Add(-time.Hour)
			svc.Scale, svc.Metadata.TemplateGeneration = 1, 2
		}, reason: "InstanceCrashed", exit: code(3)},
		"another service's": {setup: func(r *exitRunner, _ *types.Service, inst *types.Instance) {
			r.codes["api-1"], inst.ServiceID = 3, "former"
		}},
		"was being torn down": {setup: func(r *exitRunner, _ *types.Service, inst *types.Instance) {
			r.codes["api-1"], inst.Status = 143, types.InstanceStatusTerminating
		}},
		"runs": {setup: func(*exitRunner, *types.Service, *types.Instance) {}, keeps: true},
	} {
		for _, stateful := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stateful=%v", name, stateful), func(t *testing.T) {
				ctx, st, rn, r, svc, events := failureFixture(t, stateful)
				inst, err := st.GetInstanceByID(ctx, "default", "api-1")
				require.NoError(t, err)
				tc.setup(rn, svc, inst)
				require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))

				for range 3 {
					require.NoError(t, r.reconcileService(ctx, svc))
				}
				inst, err = st.GetInstanceByID(ctx, "default", "api-1")
				require.NoError(t, err)
				assert.Equal(t, tc.keeps, inst.CountsTowardScale())

				got := events.failures()
				if tc.reason == "" {
					assert.Empty(t, got)
					return
				}
				require.Len(t, got, 1, "one for the instance, however often it is looked at")
				e := got[0]
				assert.Equal(t, tc.reason, e.Reason)
				assert.Equal(t, tc.exit, e.ExitCode)
				assert.Equal(t, "api-1", e.UID)
				assert.Equal(t, "api", e.Service)
				assert.Equal(t, int64(1), e.TemplateGeneration, "what it ran, not what replaces it")
			})
		}
	}
}

// A health restart stops the container itself, so what the reconciler finds
// afterwards is no crash.
func TestRestart_RecordsTheReasonOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		reason instancectl.RestartReason
		code   int // it had ended before, if not 0
		gone   bool
		policy types.RestartPolicy
		want   []string
	}{
		"health check failed":          {reason: instancectl.RestartReasonHealthCheckFailure, want: []string{"HealthCheckFailed"}},
		"had crashed by itself":        {reason: instancectl.RestartReasonHealthCheckFailure, code: 3, want: []string{"InstanceCrashed"}},
		"had lost its container":       {reason: instancectl.RestartReasonHealthCheckFailure, gone: true, want: []string{"InstanceLost"}},
		"asked for":                    {reason: instancectl.RestartReasonManual},
		"not restarted, by its policy": {reason: instancectl.RestartReasonHealthCheckFailure, policy: types.RestartPolicyNever},
	} {
		for _, stateful := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stateful=%v", name, stateful), func(t *testing.T) {
				ctx, st, rn, r, svc, events := failureFixture(t, stateful)
				svc.RestartPolicy = tc.policy
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
				if tc.code != 0 {
					rn.codes["api-1"] = tc.code
				}
				if tc.gone {
					rn.errs["api-1"] = errdefs.ErrNotFound
				}
				inst, err := st.GetInstanceByID(ctx, "default", "api-1")
				require.NoError(t, err)
				require.NoError(t, r.instanceController.(*instancectl.Controller).RestartInstance(ctx, inst, tc.reason))
				// As seen by a reconcile that read it before.
				inst.Status = types.InstanceStatusRunning
				r.instanceController.RecordFailure(ctx, inst)
				if tc.policy == "" {
					require.NoError(t, r.reconcileService(ctx, svc))
				}

				var got []string
				for _, e := range events.failures() {
					got = append(got, e.Reason)
				}
				assert.Equal(t, tc.want, got)
			})
		}
	}
}

// Each is recorded at its own turn: runed can be killed while it removes the
// one before, and then looks at the others again.
func TestReconcile_RecordsARepairAtItsTurn(t *testing.T) {
	ctx, _, rn, r, svc, events := failureFixture(t, false)
	rn.codes["api-0"], rn.codes["api-1"] = 3, 3
	before := []int{}
	rn.onStop = func() { before = append(before, len(events.failures())) }
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, []int{1, 2}, before)
}

// `rune restart` replaces every instance through the reconciler. Their
// containers still run, so none of them is recorded as failed.
func TestRestartService_RecordsNothing(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			ctx, st, rn, r, svc, events := failureFixture(t, stateful)
			old := map[string]bool{}
			for _, inst := range liveInstances(t, ctx, st) {
				old[inst.ID] = true
			}
			require.Len(t, old, 3)
			svc.Metadata.Generation++
			svc.Metadata.TemplateGeneration = svc.Metadata.Generation // as RestartService does
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			for range 10 {
				require.NoError(t, r.reconcileService(ctx, svc))
				for _, inst := range liveInstances(t, ctx, st) { // the new ones serve
					if !old[inst.ID] {
						past := time.Now().Add(-time.Minute)
						inst.Status, inst.LastTransitionAt = types.InstanceStatusRunning, &past
						rn.StatusResults[inst.ID] = types.InstanceStatusRunning
						require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
					}
				}
			}
			for id := range old {
				inst, err := st.GetInstanceByID(ctx, "default", id)
				require.NoError(t, err)
				assert.False(t, inst.CountsTowardScale(), "%s was not replaced", id)
			}
			assert.Empty(t, events.failures())
		})
	}
}

// What ended while runed was down is told apart from a crash, since a reboot
// ends every container. What ends once runed runs again is a crash.
func TestReconcile_RecordsWhatStoppedWhileDown(t *testing.T) {
	code := func(c int32) *int32 { return &c }
	for name, tc := range map[string]downCase{
		"a reboot": {down: map[string]int{"api-0": 143, "api-1": 0, "api-2": 137},
			want: map[string]string{"api-0": "InstanceStoppedWhileDown", "api-1": "InstanceStoppedWhileDown", "api-2": "InstanceStoppedWhileDown"},
			exit: map[string]*int32{"api-0": code(143), "api-1": code(0), "api-2": code(137)}},
		"a crash while down": {down: map[string]int{"api-1": 3}, gone: "api-2",
			want: map[string]string{"api-1": "InstanceStoppedWhileDown", "api-2": "InstanceLost"},
			exit: map[string]*int32{"api-1": code(3)}},
		"a crash right after the start": {after: map[string]int{"api-1": 3},
			want: map[string]string{"api-1": "InstanceCrashed"}, exit: map[string]*int32{"api-1": code(3)}},
	} {
		for _, stateful := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stateful=%v", name, stateful), func(t *testing.T) { tc.run(t, stateful) })
		}
	}
}

type downCase struct {
	down, after map[string]int // exit codes before and after runed starts
	gone        string         // removed while runed was down
	want        map[string]string
	exit        map[string]*int32
}

func (tc downCase) run(t *testing.T, stateful bool) {
	ctx, _, rn, r, svc, events := failureFixture(t, stateful)
	for id, c := range tc.down {
		rn.codes[id] = c
	}
	if tc.gone != "" {
		rn.errs[tc.gone] = errdefs.ErrNotFound
	}
	_, told, err := r.instanceController.MarkStoppedWhileDown(ctx, time.Now())
	require.NoError(t, err)
	require.True(t, told)
	for id, c := range tc.after {
		rn.codes[id] = c
	}
	for range 3 {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	got, exit := map[string]string{}, map[string]*int32{}
	for _, e := range events.failures() {
		require.NotContains(t, got, e.UID, "one event per instance")
		got[e.UID], exit[e.UID] = e.Reason, e.ExitCode
		want := types.EventLevelWarn
		if e.Reason == "InstanceCrashed" {
			want = types.EventLevelError
		}
		assert.Equal(t, want, e.Level, e.Reason)
	}
	assert.Equal(t, tc.want, got)
	for id, c := range tc.exit {
		assert.Equal(t, c, exit[id], id)
	}
}

// The mark lasts only until the instance is written again: a replacement, or
// the same record once it runs, crashing later is a crash.
func TestReconcile_StoppedWhileDownDoesNotStick(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			ctx, st, rn, r, svc, events := failureFixture(t, stateful)
			rn.codes["api-0"], rn.codes["api-1"] = 143, 143
			_, _, err := r.instanceController.MarkStoppedWhileDown(ctx, time.Now())
			require.NoError(t, err)
			for _, id := range []string{"api-0", "api-1"} {
				marked, err := st.GetInstanceByID(ctx, "default", id)
				require.NoError(t, err)
				require.True(t, instancectl.StoppedWhileDown(marked), id)
			}
			// api-0 runs again in place before any reconcile; its record keeps the reason.
			again, err := st.GetInstanceByID(ctx, "default", "api-0")
			require.NoError(t, err)
			again.Status = types.InstanceStatusRunning
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", again.ID, again))
			delete(rn.codes, "api-0")
			for range 3 {
				require.NoError(t, r.reconcileService(ctx, svc))
			}
			require.Len(t, events.failures(), 1)

			// Everything left serves, then each crashes.
			for _, inst := range liveInstances(t, ctx, st) {
				past := time.Now().Add(-time.Minute)
				inst.Status, inst.LastTransitionAt = types.InstanceStatusRunning, &past
				require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
				rn.codes[inst.ID] = 3
			}
			for range 3 {
				require.NoError(t, r.reconcileService(ctx, svc))
			}
			got := events.failures()
			require.Len(t, got, 4)
			for _, e := range got[1:] {
				assert.Equal(t, "InstanceCrashed", e.Reason, e.UID)
			}
		})
	}
}

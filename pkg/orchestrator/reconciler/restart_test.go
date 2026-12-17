package reconciler

import (
	"context"
	"errors"
	"testing"
	"time"

	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartFixture is a service with one healthy instance, "api-0", whose
// template is the current one.
func restartFixture(t *testing.T, kind string) (context.Context, *store.TestStore, *staleRunner, *Reconciler, *types.Service) {
	t.Helper()
	ctx, st, tr, r := updateFixture(t)
	sr := &staleRunner{TestRunner: tr, stale: map[string]string{}}
	useRunner(r, st, sr)
	svc := updateSvc(t, ctx, st, 1, 1)
	switch kind {
	case "stateful":
		svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}}}
	case "shared claim":
		svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", Claim: &types.VolumeClaim{Name: "data"}}}
	}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for _, vol := range []string{"data", "data-api-0"} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol, &types.Volume{
			ID: vol, Name: vol, Namespace: "default", Handle: "/v/" + vol, Status: types.VolumeStatusBound}))
	}
	seedInstance(t, ctx, st, tr, svc, "api-0", 1, time.Minute)
	return ctx, st, sr, r, svc
}

var restartKinds = []string{"stateful", "shared claim", "stateless"}

// only returns the one instance that fills a slot.
func only(t *testing.T, ctx context.Context, st *store.TestStore) *types.Instance {
	t.Helper()
	var found []types.Instance
	for _, inst := range liveInstances(t, ctx, st) {
		if inst.CountsTowardScale() {
			found = append(found, inst)
		}
	}
	require.Len(t, found, 1)
	return &found[0]
}

// ensureWith is the part of a reconcile after it has read the instances.
func ensureWith(ctx context.Context, r *Reconciler, svc *types.Service, data *ServiceInstanceData) error {
	if serviceHasStableIdentity(svc) {
		return r.ensureStatefulInstances(ctx, svc, data)
	}
	return r.ensureStatelessInstances(ctx, svc, data, false)
}

func restarts(inst *types.Instance) int {
	if inst.Metadata == nil {
		return 0
	}
	return inst.Metadata.RestartCount
}

// A failed liveness check stops the instance, and the reconciler, which may
// run at any moment meanwhile, makes the only replacement. If both made one,
// two containers would write to the same volume.
func TestRestart_MakesOneReplacement(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			ic := r.instanceController.(*instancectl.Controller)
			for n := 1; n <= 3; n++ {
				old := only(t, ctx, st)
				created := len(sr.CreatedInstances)
				sr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
					sr.StopFunc = nil
					require.NoError(t, r.reconcileService(ctx, svc))
					if kind != "stateless" {
						assert.Len(t, sr.CreatedInstances, created, "the old container hasn't stopped yet")
					}
					assert.NotContains(t, sr.RemovedInstances, old.ID)
					sr.StatusResults[old.ID] = types.InstanceStatusStopped
					return nil
				}
				require.NoError(t, ic.RestartInstance(ctx, old, instancectl.RestartReasonHealthCheckFailure))
				require.NoError(t, r.reconcileService(ctx, svc))
				require.NoError(t, r.reconcileService(ctx, svc))

				assert.Len(t, sr.CreatedInstances, created+1)
				now := only(t, ctx, st)
				assert.NotEqual(t, old.ID, now.ID)
				assert.Equal(t, old.Name, now.Name)
				assert.Equal(t, n, restarts(now), "the restart backoff continues from this")
				kept, err := st.GetInstanceByID(ctx, "default", old.ID)
				require.NoError(t, err)
				assert.Equal(t, types.InstanceStatusFailed, kept.Status, "kept for its logs")
				assert.NotContains(t, sr.RemovedInstances, old.ID)
			}
		})
	}
}

// The restart can also end between the moment the reconciler reads the
// instances and the moment it acts on them.
func TestRestart_EndingDuringAReconcile(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			data, err := r.getServiceInstances(ctx, svc)
			require.NoError(t, err)
			ic := r.instanceController.(*instancectl.Controller)
			require.NoError(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
			sr.StatusResults["api-0"] = types.InstanceStatusStopped

			require.NoError(t, ensureWith(ctx, r, svc, data))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
			assert.Equal(t, 1, restarts(only(t, ctx, st)))
			kept, err := st.GetInstanceByID(ctx, "default", "api-0")
			require.NoError(t, err)
			assert.Equal(t, types.InstanceStatusFailed, kept.Status)
		})
	}
}

// The reconciler can also have read the instance before the restart, and find
// its container stopped while the restart still has to finish.
func TestRestart_IsNotCutShort(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			sr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
				sr.StopFunc = nil
				data, err := r.getServiceInstances(ctx, svc)
				require.NoError(t, err)
				data.Instances[0].Status = types.InstanceStatusRunning
				sr.StatusResults["api-0"] = types.InstanceStatusStopped
				require.NoError(t, ensureWith(ctx, r, svc, data))
				if kind != "stateless" {
					assert.Len(t, sr.CreatedInstances, 1)
				}
				return nil
			}
			ic := r.instanceController.(*instancectl.Controller)
			require.NoError(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
			assert.Equal(t, 1, restarts(only(t, ctx, st)))
			assert.NotContains(t, sr.RemovedInstances, "api-0", "kept for its logs")
		})
	}
}

// A container that somebody else removed is as good as stopped.
func TestRestart_OfAContainerThatIsGone(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			sr.gone = true
			ic := r.instanceController.(*instancectl.Controller)
			require.NoError(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)

			leave(t, ctx, st, only(t, ctx, st).ID)
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 3)
		})
	}
}

// Docker may be unable to stop the container, or runed may be killed before it
// has. The instance is left Terminating in both cases.
func TestRestart_WaitsUntilTheOldContainerIsGone(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			inst := only(t, ctx, st)
			inst.Status = types.InstanceStatusStarting // was never ready
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
			sr.stuck = true
			ic := r.instanceController.(*instancectl.Controller)
			require.Error(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
			left, err := st.GetInstanceByID(ctx, "default", "api-0")
			require.NoError(t, err)
			assert.Equal(t, types.InstanceStatusTerminating, left.Status)

			useRunner(r, st, sr) // the next runed knows nothing of the restart
			if kind != "stateless" {
				for _, container := range []types.InstanceStatus{types.InstanceStatusRunning, types.InstanceStatusFailed} {
					sr.StatusResults["api-0"] = container
					sr.stops = 0
					require.NoError(t, r.reconcileService(ctx, svc))
					assert.Len(t, sr.CreatedInstances, 1)
					assert.Equal(t, 1, sr.stops, "each attempt can take as long as Docker waits")
				}
			}
			sr.stuck = false
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
			assert.Contains(t, sr.RemovedInstances, "api-0")
			assert.Equal(t, 1, restarts(only(t, ctx, st)))
		})
	}
}

// An update replaces instances too.
func TestReconcile_AnUpdateKeepsOneWriterPerVolume(t *testing.T) {
	for _, kind := range restartKinds[:2] {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			svc.Image = "app:v2"
			svc.Metadata.Generation, svc.Metadata.TemplateGeneration = 2, 2
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			sr.stuck = true
			for range 3 {
				require.NoError(t, r.reconcileService(ctx, svc))
			}
			assert.Len(t, sr.CreatedInstances, 1)
			assert.Equal(t, types.InstanceStatusTerminating, only(t, ctx, st).Status)
			sr.stuck = false
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
			assert.Zero(t, restarts(only(t, ctx, st)), "an update is not a restart")
		})
	}
}

// failingRetire is an instance controller that can't reach its store.
type failingRetire struct{ InstanceOps }

func (failingRetire) RetireInstance(context.Context, *types.Instance, bool) error {
	return errors.New("store unavailable")
}

func TestReconcile_WaitsWhenTheTeardownCouldNotStart(t *testing.T) {
	for _, kind := range restartKinds[:2] {
		t.Run(kind, func(t *testing.T) {
			ctx, _, sr, r, svc := restartFixture(t, kind)
			sr.StatusResults["api-0"] = types.InstanceStatusFailed
			r.instanceController = failingRetire{r.instanceController}
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 1)
		})
	}
}

// So does the repair of an instance that looks broken, as it can be one that
// Docker is too busy to tell about.
func TestReconcile_ARepairKeepsOneWriterPerVolume(t *testing.T) {
	for _, kind := range restartKinds[:2] {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			sr.StatusResults["api-0"] = types.InstanceStatusFailed
			sr.stuck = true
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 1)
			sr.stuck = false
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
			assert.Zero(t, restarts(only(t, ctx, st)), "a crash is not a restart")
		})
	}
}

// A container can outlive its record, for instance when it was created just
// before runed was killed.
func TestReconcile_WaitsForAContainerWithoutAnInstance(t *testing.T) {
	for _, kind := range restartKinds[:2] {
		t.Run(kind, func(t *testing.T) {
			ctx, st, _, r, svc := restartFixture(t, kind)
			require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-0"))
			lost := &types.Instance{ID: "lost", Name: "default-api-0-1234abcd", Status: types.InstanceStatusRunning}
			require.NoError(t, ensureWith(ctx, r, svc, &ServiceInstanceData{OrphanedInstances: []*types.Instance{lost}}))
			assert.Empty(t, liveInstances(t, ctx, st))

			lost.Status = types.InstanceStatusStopped
			require.NoError(t, ensureWith(ctx, r, svc, &ServiceInstanceData{OrphanedInstances: []*types.Instance{lost}}))
			assert.Len(t, liveInstances(t, ctx, st), 1)
		})
	}
}

// Without a replacement for a long time, as with a service scaled to zero, the
// next instance is a new one.
func TestRestart_IsForgottenAfterAWhile(t *testing.T) {
	ctx, st, sr, r, svc := restartFixture(t, "stateless")
	ic := r.instanceController.(*instancectl.Controller)
	require.NoError(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
	sr.StatusResults["api-0"] = types.InstanceStatusStopped
	old, err := st.GetInstanceByID(ctx, "default", "api-0")
	require.NoError(t, err)
	past := time.Now().Add(-11 * time.Minute)
	old.FailedAt = &past
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", old.ID, old))
	require.NoError(t, r.reconcileService(ctx, svc))
	now := only(t, ctx, st)
	assert.NotEqual(t, "api-0", now.Name)
	assert.Zero(t, restarts(now))
}

// Housekeeping removes containers that belong to no instance. One kept for its
// logs does belong to one, unless it runs again.
func TestGetServiceInstances_KeepsAFailedInstancesContainer(t *testing.T) {
	for name, tc := range map[string]struct {
		container types.InstanceStatus
		failed    time.Duration
		orphan    bool
	}{
		"stopped":                  {types.InstanceStatusStopped, time.Hour, false},
		"listed before it stopped": {types.InstanceStatusRunning, time.Second, false},
		"running":                  {types.InstanceStatusRunning, time.Hour, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, "stateless")
			inst := only(t, ctx, st)
			at := time.Now().Add(-tc.failed)
			inst.Status, inst.FailedAt = types.InstanceStatusFailed, &at
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
			listed := *inst
			listed.Status = tc.container
			sr.Instances = map[string]*types.Instance{inst.ID: &listed}

			data, err := r.getServiceInstances(ctx, svc)
			require.NoError(t, err)
			assert.Empty(t, data.Instances)
			assert.Equal(t, tc.orphan, len(data.OrphanedInstances) == 1)
		})
	}
}

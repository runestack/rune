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
	case "host port":
		svc.Ports[0].HostPort = 8080
	}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	for _, vol := range []string{"data", "data-api-0"} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol, &types.Volume{
			ID: vol, Name: vol, Namespace: "default", Handle: "/v/" + vol, Status: types.VolumeStatusBound}))
	}
	seedInstance(t, ctx, st, tr, svc, "api-0", 1, time.Minute)
	return ctx, st, sr, r, svc
}

// Two instances of any but a stateless one get in each other's way.
var restartKinds = []string{"stateful", "shared claim", "host port", "stateless"}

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
		return r.ensureStatefulInstances(ctx, svc, data, false)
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
				old.CreatedAt = time.Now().Add(-11 * time.Minute) // long enough not to wait
				require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", old.ID, old))
				created := len(sr.CreatedInstances)
				sr.StopFunc = func(context.Context, *types.Instance, time.Duration) error {
					sr.StopFunc = nil
					require.NoError(t, r.reconcileService(ctx, svc))
					if kind != "stateless" {
						assert.Len(t, sr.CreatedInstances, created, "the old container hasn't stopped yet")
					}
					assert.NotContains(t, sr.RemovedInstances, old.ID)
					sr.stopped(old.ID)
					return nil
				}
				require.NoError(t, ic.RestartInstance(ctx, old, instancectl.RestartReasonHealthCheckFailure))
				require.NoError(t, r.reconcileService(ctx, svc))
				require.NoError(t, r.reconcileService(ctx, svc))

				assert.Len(t, sr.CreatedInstances, created+1)
				now := only(t, ctx, st)
				assert.NotEqual(t, old.ID, now.ID)
				assert.Equal(t, old.Name, now.Name)
				assert.Equal(t, n, restarts(now), "the count goes on")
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
			sr.stopped("api-0")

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
				sr.stopped("api-0")
				err = ensureWith(ctx, r, svc, data)
				if kind != "stateless" {
					// It waits for the restart, as for any container being stopped.
					assert.ErrorContains(t, err, "an old container may still be running")
					assert.Len(t, sr.CreatedInstances, 1)
				} else {
					require.NoError(t, err)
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

// The restart can end while the pass asks the runner: the container is stopped,
// no teardown runs any more, and only the pass's copy still says Running. It is
// no crash, and the record kept for its logs stays.
func TestRestart_EndingWhileTheRunnerIsAsked(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			data, err := r.getServiceInstances(ctx, svc)
			require.NoError(t, err)
			ic := r.instanceController.(*instancectl.Controller)
			sr.onStatus = func(id string) {
				if id != "api-0" {
					return
				}
				sr.onStatus = nil
				require.NoError(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
				sr.stopped("api-0")
			}
			require.NoError(t, ensureWith(ctx, r, svc, data))
			require.Nil(t, sr.onStatus, "the runner wasn't asked")
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
			assert.Equal(t, 1, restarts(only(t, ctx, st)))
			assert.Equal(t, 1, streak(only(t, ctx, st)), "counted twice")
			kept, err := st.GetInstanceByID(ctx, "default", "api-0")
			require.NoError(t, err)
			assert.Equal(t, types.InstanceStatusFailed, kept.Status)
			assert.NotContains(t, sr.RemovedInstances, "api-0", "kept for its logs")
		})
	}
}

// Its record can also be gone by then: the pass leaves it out, and waits for
// nothing.
func TestRestart_RemovedWhileTheRunnerIsAsked(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			data, err := r.getServiceInstances(ctx, svc)
			require.NoError(t, err)
			sr.onStatus = func(id string) {
				sr.onStatus = nil
				sr.stopped(id)
				require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", id))
			}
			require.NoError(t, ensureWith(ctx, r, svc, data))
			require.Nil(t, sr.onStatus, "the runner wasn't asked")
			assert.Empty(t, sr.RemovedInstances, "torn down again")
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

			seen := &recordingEventLog{}
			useRunner(r, st, sr, instancectl.WithEventLog(seen)) // the next runed knows nothing of the restart
			if kind != "stateless" {
				for _, container := range []types.InstanceStatus{types.InstanceStatusRunning, types.InstanceStatusFailed} {
					sr.StatusResults["api-0"] = container
					sr.stops = 0
					require.NoError(t, r.reconcileService(ctx, svc))
					assert.Len(t, sr.CreatedInstances, 1)
					assert.Equal(t, 1, sr.stops, "each attempt can take as long as Docker waits")
				}
				assert.Equal(t, 1, seen.countOf("StopFailed"), "said once, not on every attempt")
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
	for _, kind := range restartKinds[:3] {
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
	for _, kind := range restartKinds[:3] {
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
	for _, kind := range restartKinds[:3] {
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

// Once it has stopped it no longer writes, whether or not it can be removed.
func TestReconcile_DoesNotWaitForARemoval(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, _, sr, r, svc := restartFixture(t, kind)
			sr.StatusResults["api-0"] = types.InstanceStatusFailed
			sr.unremovable = true
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
		})
	}
}

// A container can outlive its record, for instance when it was created just
// before runed was killed.
func TestReconcile_WaitsForAContainerWithoutAnInstance(t *testing.T) {
	for _, kind := range restartKinds[:3] {
		t.Run(kind, func(t *testing.T) {
			ctx, st, _, r, svc := restartFixture(t, kind)
			require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-0"))
			lost := &types.Instance{ID: "lost", Name: "default-api-0-1234abcd", Status: types.InstanceStatusRunning}
			require.ErrorContains(t, ensureWith(ctx, r, svc, &ServiceInstanceData{OrphanedInstances: []*types.Instance{lost}}), "may still be running")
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
	sr.stopped("api-0")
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
		first, then types.InstanceStatus
		orphan      bool
	}{
		"stopped":                  {types.InstanceStatusStopped, types.InstanceStatusStopped, false},
		"listed before it stopped": {types.InstanceStatusRunning, types.InstanceStatusStopped, false},
		"running":                  {types.InstanceStatusRunning, types.InstanceStatusRunning, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, "stateful")
			inst := only(t, ctx, st)
			now := time.Now()
			inst.Status, inst.FailedAt = types.InstanceStatusFailed, &now
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
			lists := []types.InstanceStatus{tc.first, tc.first, tc.then} // Docker and processes, each time
			sr.onList = func() error {
				sr.Instances = map[string]*types.Instance{inst.ID: {
					ID: inst.ID, Name: "rune-init-0", Namespace: "default", ServiceName: svc.Name, Status: lists[0]}}
				if len(lists) > 1 {
					lists = lists[1:]
				}
				return nil
			}

			data, err := r.getServiceInstances(ctx, svc)
			require.NoError(t, err)
			assert.Empty(t, data.Instances)
			assert.Equal(t, tc.orphan, len(data.OrphanedInstances) == 1)
			assert.Equal(t, tc.orphan, orphanMayRun(svc, data, "api-0"), "whatever the container is called")
		})
	}
}

// Without a list of the containers there may be one that nobody knows of.
func TestReconcile_WaitsWhenContainersCannotBeListed(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			inst := only(t, ctx, st)
			inst.Status = types.InstanceStatusDeleted
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
			sr.Instances = map[string]*types.Instance{}
			sr.onList = func() error { return errors.New("daemon busy") }
			require.NoError(t, r.reconcileService(ctx, svc))
			if kind != "stateless" {
				assert.Len(t, sr.CreatedInstances, 1)
			}
			sr.onList = nil
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2)
		})
	}
}

// Processes that can't be listed don't concern a service that has none.
func TestReconcile_OnlyItsOwnRunnerMatters(t *testing.T) {
	ctx, st, sr, r, svc := restartFixture(t, "stateful")
	require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-0"))
	sr.Instances = map[string]*types.Instance{}
	calls := 0
	sr.onList = func() error {
		if calls++; calls%2 == 0 { // Docker is always listed first
			return errors.New("process runner broken")
		}
		return nil
	}
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Len(t, sr.CreatedInstances, 2)
}

// An instance whose creation failed is created later, in place. By then a
// container without an instance may have turned up.
func TestReconcile_ARetriedCreateWaitsToo(t *testing.T) {
	for _, kind := range restartKinds[:3] {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			inst := only(t, ctx, st)
			inst.Status, inst.ContainerEverCreatedAt, inst.ContainerID = types.InstanceStatusFailed, nil, ""
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
			sr.Instances = map[string]*types.Instance{}
			lost := &types.Instance{ID: "lost", Name: "default-api-0-1234abcd", Status: types.InstanceStatusRunning}
			data := func() *ServiceInstanceData {
				return &ServiceInstanceData{Instances: []types.Instance{*inst}, OrphanedInstances: []*types.Instance{lost}}
			}
			require.ErrorContains(t, ensureWith(ctx, r, svc, data()), "may still be running")
			assert.Len(t, sr.CreatedInstances, 1)
			lost.Status = types.InstanceStatusStopped
			require.NoError(t, ensureWith(ctx, r, svc, data()))
			assert.Len(t, sr.CreatedInstances, 2)
		})
	}
}

// A scale-down that can't stop a container keeps its instance, so that scaling
// up again doesn't put a second one on its volume.
func TestReconcile_ScaleDownAndUpKeepsOneWriterPerVolume(t *testing.T) {
	ctx, st, sr, r, svc := restartFixture(t, "stateful")
	scale := func(n int) {
		svc.Scale = n
		require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
		require.NoError(t, r.reconcileService(ctx, svc))
		require.NoError(t, r.reconcileService(ctx, svc))
	}
	sr.stuck = true
	scale(0)
	sr.stops = 0
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, 1, sr.stops, "each attempt can take as long as Docker waits")
	scale(1)
	assert.Len(t, sr.CreatedInstances, 1)
	sr.stuck = false
	scale(1)
	assert.Len(t, sr.CreatedInstances, 2)
	scale(0)
	assert.Empty(t, liveInstances(t, ctx, st))
}

// The dependencies were ready when it first started, and may need it to be
// ready again.
func TestRestart_DoesNotWaitForDependencies(t *testing.T) {
	for _, kind := range restartKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, st, sr, r, svc := restartFixture(t, kind)
			svc.Dependencies = []types.DependencyRef{{Service: "absent", Namespace: "default"}}
			svc.Scale = 2
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			ic := r.instanceController.(*instancectl.Controller)
			require.NoError(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 2, "the second replica still waits")
			assert.Equal(t, 1, restarts(only(t, ctx, st)))
		})
	}
}

// The reconciler may act on what it read before a restart marked the instance.
func TestRestart_SurvivesAStaleCopy(t *testing.T) {
	ctx, st, sr, r, svc := restartFixture(t, "stateful")
	data, err := r.getServiceInstances(ctx, svc)
	require.NoError(t, err)
	sr.stuck = true
	ic := r.instanceController.(*instancectl.Controller)
	require.Error(t, ic.RestartInstance(ctx, only(t, ctx, st), instancectl.RestartReasonHealthCheckFailure))
	sr.stuck = false
	sr.stopped("api-0")
	// Its record says it is being stopped, whatever the copy says.
	assert.ErrorContains(t, ensureWith(ctx, r, svc, data), "an old container may still be running")
	require.NoError(t, r.reconcileService(ctx, svc)) // which its record's change starts
	assert.Equal(t, 1, restarts(only(t, ctx, st)))
}

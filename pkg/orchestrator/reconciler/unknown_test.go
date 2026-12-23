package reconciler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// While Docker restarts, or runed stops, a status call fails although the
// container runs. Nothing may be replaced, added or removed because of that.
func TestReconcile_LeavesInstancesAloneWithoutAnAnswer(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			sr.gone = true
			sr.CreatedInstances = nil // the seeded ones
			if !stateful {
				svc.Scale = 4
			}
			svc.Metadata.TemplateGeneration = 2 // an update is under way
			svc.Update = &types.UpdateStatus{TemplateGeneration: 2, Desired: svc.Scale, Outdated: 3, StartedAt: time.Now(), LastProgressAt: time.Now()}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))

			sr.noAnswer = context.Canceled
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Empty(t, sr.CreatedInstances)
			assert.Zero(t, sr.stops)
			live := liveInstances(t, ctx, st)
			require.Len(t, live, 3)
			for _, inst := range live {
				assert.Equal(t, types.InstanceStatusRunning, inst.Status)
			}
			var after types.Service
			require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", svc.Name, &after))
			require.NotNil(t, after.Update, "the update isn't complete")
			assert.Equal(t, 3, after.Update.Outdated)

			sr.noAnswer = nil
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.NotEmpty(t, sr.CreatedInstances, "goes on once Docker answers")
		})
	}
}

// Docker knowing no such container is an answer.
func TestReconcile_ReplacesAContainerThatIsGone(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, _, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			sr.gone = true
			sr.CreatedInstances = nil
			delete(sr.Instances, "api-1")
			delete(sr.StatusResults, "api-1")
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 1)
		})
	}
}

// A replacement waits for a container that may be running. Pending is how the
// runner lists one that was created and never started.
func TestMayBeRunning(t *testing.T) {
	for status, want := range map[types.InstanceStatus]bool{
		types.InstanceStatusRunning: true,
		"":                          true, // paused, say
		types.InstanceStatusPending: false,
		types.InstanceStatusStopped: false,
		types.InstanceStatusFailed:  false,
		types.InstanceStatusExited:  false,
	} {
		assert.Equal(t, want, mayBeRunning(&types.Instance{Status: status}), "%q", status)
	}
}

func reload(t *testing.T, ctx context.Context, st *store.TestStore, svc *types.Service) *types.Service {
	t.Helper()
	var fresh types.Service
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &fresh))
	return &fresh
}

// A release counts as done once its services are Running, and a scale to 0
// once its generation is observed.
func TestReconcile_IsNotDoneWithoutAnAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		stateful bool
		change   func(*types.Service)
		status   types.ServiceStatus
	}{
		"cast":                {change: func(s *types.Service) { s.Metadata.TemplateGeneration = 2 }, status: types.ServiceStatusDeploying},
		"cast, stateful":      {stateful: true, change: func(s *types.Service) { s.Metadata.TemplateGeneration = 2 }, status: types.ServiceStatusDeploying},
		"scaled up":           {change: func(s *types.Service) { s.Scale = 4 }, status: types.ServiceStatusDeploying},
		"scaled up, stateful": {stateful: true, change: func(s *types.Service) { s.Scale = 4 }, status: types.ServiceStatusDeploying},
		"nothing to do":       {change: func(s *types.Service) { s.Metadata.ObservedGeneration = 2 }, status: types.ServiceStatusRunning},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, tc.stateful)
			sr.stale = map[string]string{}
			svc.Metadata.Generation, svc.Metadata.ObservedGeneration = 2, 1
			tc.change(svc)
			before := svc.Metadata.ObservedGeneration
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-api-3", &types.Volume{
				ID: "data-api-3", Name: "data-api-3", Namespace: "default", Handle: "/v/api-3", Status: types.VolumeStatusBound}))
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))

			sr.noAnswer = errors.New("daemon restarting")
			require.NoError(t, r.reconcileService(ctx, svc))
			after := reload(t, ctx, st, svc)
			assert.Equal(t, tc.status, after.Status)
			assert.Equal(t, types.ServiceReasonUnknown, after.StatusReason)
			assert.Contains(t, after.StatusMessage, "can't tell whether all its instances are running")
			assert.Contains(t, after.StatusMessage, "rune stop api -n default")
			assert.Equal(t, before, after.Metadata.ObservedGeneration)

			sr.noAnswer = errors.New("daemon restarting, try 2")
			sawWrite := after.StatusMessage
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Equal(t, sawWrite, reload(t, ctx, st, svc).StatusMessage, "each write makes the service reconcile again")

			sr.noAnswer = nil
			for range 10 {
				require.NoError(t, r.reconcileService(ctx, svc))
				settle(t, ctx, st, sr)
			}
			after = reload(t, ctx, st, svc)
			assert.Equal(t, types.ServiceStatusRunning, after.Status, after.StatusMessage)
			assert.Empty(t, after.StatusReason)
			assert.Equal(t, int64(2), after.Metadata.ObservedGeneration)
		})
	}
}

// Nor is it done while a new instance waits for an old container to go.
func TestReconcile_IsNotDoneWhileAnInstanceWaits(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	sr.stale = map[string]string{}
	svc.Scale, svc.Metadata.Generation = 4, 2
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	sr.onList = func() error { return errors.New("daemon busy") }
	require.NoError(t, r.reconcileService(ctx, svc))
	after := reload(t, ctx, st, svc)
	assert.Equal(t, types.ServiceStatusDeploying, after.Status)
	assert.Contains(t, after.StatusMessage, "an old container may still be running")
	assert.Zero(t, after.Metadata.ObservedGeneration)
}

func TestReconcile_IsNotDoneWithoutAnAnswerAtTheEnd(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	sr.stale = map[string]string{}
	svc.Metadata.Generation, svc.Metadata.ObservedGeneration = 2, 1
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	lists := 0
	sr.onList = func() error {
		if lists++; lists == 3 { // for the status: each pass lists two runners
			sr.noAnswer = errors.New("daemon restarting")
		}
		return nil
	}
	require.NoError(t, r.reconcileService(ctx, svc))
	after := reload(t, ctx, st, svc)
	assert.Equal(t, types.ServiceStatusDeploying, after.Status)
	assert.Equal(t, int64(1), after.Metadata.ObservedGeneration)
}

func TestReconcile_ShowsWhatIsShortOrFailedWithoutAnAnswer(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	sr.stale = map[string]string{}
	svc.Metadata.ObservedGeneration = svc.Metadata.Generation
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", "api-2"))
	sr.noAnswer = errors.New("daemon restarting")
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, types.ServiceStatusDeploying, reload(t, ctx, st, svc).Status)

	inst := liveInstances(t, ctx, st)[0]
	inst.Status, inst.ContainerEverCreatedAt = types.InstanceStatusStalled, nil
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
	require.NoError(t, r.reconcileService(ctx, svc))
	after := reload(t, ctx, st, svc)
	assert.Equal(t, types.ServiceStatusFailed, after.Status)
	assert.Equal(t, types.ServiceReasonLaunchFailed, after.StatusReason)
}

func TestReconcile_StaysStalledWithoutAnAnswer(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	sr.stale = map[string]string{}
	svc.Metadata.TemplateGeneration = 2
	long := time.Now().Add(-24 * time.Hour)
	svc.Update = &types.UpdateStatus{TemplateGeneration: 2, Desired: 3, Outdated: 3, StartedAt: long, LastProgressAt: long}
	svc.Status, svc.StatusReason = types.ServiceStatusFailed, types.ServiceReasonUpdateStalled
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	sr.noAnswer = context.Canceled
	require.NoError(t, r.reconcileService(ctx, svc))
	after := reload(t, ctx, st, svc)
	assert.Equal(t, types.ServiceStatusFailed, after.Status)
	assert.Equal(t, types.ServiceReasonUpdateStalled, after.StatusReason)
}

// Docker can fail to inspect a container for good. What the user asks for must
// not wait for that.
func TestReconcile_StopsAServiceWithoutAnAnswer(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			svc.Scale, svc.Metadata.Generation = 0, 2
			svc.Update = &types.UpdateStatus{Outdated: 3, Message: "an update was under way"}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))

			sr.noAnswer, sr.mute, sr.stuck = errors.New("no such file"), "api-1", true
			require.NoError(t, r.reconcileService(ctx, svc))
			for _, inst := range liveInstances(t, ctx, st) {
				if inst.ID == "api-1" {
					assert.Equal(t, types.InstanceStatusTerminating, inst.Status, "it may still run")
				}
			}
			assert.NotEmpty(t, liveInstances(t, ctx, st))
			after := reload(t, ctx, st, svc)
			assert.Equal(t, types.ServiceStatusStopping, after.Status)
			assert.Empty(t, after.StatusReason)

			sr.stuck = false
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Empty(t, liveInstances(t, ctx, st))
			assert.Equal(t, int64(2), reload(t, ctx, st, svc).Metadata.ObservedGeneration)
		})
	}
}

// Docker's list still tells that a container has ended.
func TestReconcile_ReplacesAnEndedContainerItCannotInspect(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			sr.CreatedInstances = nil
			sr.noAnswer, sr.mute = errors.New("no such file"), "api-1"
			listed := *sr.Instances["api-1"]
			listed.Status = types.InstanceStatusStopped
			sr.Instances["api-1"] = &listed
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 1)
			assert.Len(t, liveInstances(t, ctx, st), 3)
		})
	}
}

// Otherwise the old container would count as the new version, and stay.
func TestUpdateInstance_DoesNotStampWithoutAnAnswer(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	svc.Metadata.TemplateGeneration = 2
	inst := liveInstances(t, ctx, st)[0]
	sr.noAnswer = errors.New("incompatible, requires recreation")
	err := r.instanceController.UpdateInstance(ctx, svc, &inst)
	require.Error(t, err)
	assert.False(t, r.isRecreationRequired(err))
	for _, inst := range liveInstances(t, ctx, st) {
		assert.Equal(t, int64(1), inst.Metadata.ServiceGeneration)
	}
}

// An update counts as observed once it has started, and casting the same
// version again clears its progress.
func TestReconcile_IsNotDoneAfterTheSameCastWithoutAnAnswer(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	sr.stale = map[string]string{}
	svc.Metadata.Generation, svc.Metadata.TemplateGeneration, svc.Metadata.ObservedGeneration = 2, 2, 2
	svc.Status = types.ServiceStatusPending
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	sr.noAnswer = errors.New("daemon restarting")
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, types.ServiceStatusDeploying, reload(t, ctx, st, svc).Status)
}

// An update can't progress during an outage, so that mustn't fail it.
func TestReconcile_DoesNotStallAfterALongOutage(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	sr.stale = map[string]string{}
	svc.Metadata.Generation, svc.Metadata.TemplateGeneration = 2, 2
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	require.NoError(t, r.reconcileService(ctx, svc))
	require.NoError(t, r.reconcileService(ctx, svc))

	sr.noAnswer = errors.New("daemon restarting")
	during := reload(t, ctx, st, svc)
	require.NotNil(t, during.Update)
	ago := time.Now().Add(-time.Hour)
	during.Update.StartedAt, during.Update.LastProgressAt = ago, ago
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, during))
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, types.ServiceReasonUnknown, reload(t, ctx, st, svc).StatusReason)

	sr.noAnswer = nil
	for range 2 {
		require.NoError(t, r.reconcileService(ctx, svc))
		after := reload(t, ctx, st, svc)
		assert.Equal(t, types.ServiceStatusDeploying, after.Status, after.StatusMessage)
	}
}

func addDependency(t *testing.T, ctx context.Context, st *store.TestStore, svc *types.Service) {
	t.Helper()
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "db", &types.Service{
		ID: "db", Name: "db", Namespace: "default", Scale: 1, Image: "db", Metadata: &types.ServiceMetadata{}}))
	svc.Dependencies = []types.DependencyRef{{Service: "db", Namespace: "default"}}
}

// A service that isn't done reconciles again after each write.
func TestReconcile_DoesNotWriteOnEveryPassWhileItWaits(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, true)
	sr.stale, sr.stuck = map[string]string{}, true
	addDependency(t, ctx, st, svc)
	inst, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	inst.Status, inst.FailureReason = types.InstanceStatusTerminating, "health-check-failure"
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	svc.Metadata.Generation, svc.Metadata.TemplateGeneration, svc.Metadata.ObservedGeneration = 2, 2, 1
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	require.NoError(t, r.reconcileService(ctx, svc))
	before := reload(t, ctx, st, svc)
	require.NotNil(t, before.Update)
	require.Equal(t, int64(1), before.Metadata.ObservedGeneration)
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Equal(t, before.Update.LastProgressAt, reload(t, ctx, st, svc).Update.LastProgressAt)

	before.Update.LastProgressAt = time.Now().Add(-24 * time.Hour)
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, before))
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Less(t, time.Since(reload(t, ctx, st, svc).Update.LastProgressAt), time.Minute, "waiting for a dependency is no stall")
}

// runed can be killed while it stops a container that can't be inspected.
func TestReconcile_FinishesATeardownWithoutAnAnswer(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			inst, err := st.GetInstanceByID(ctx, "default", "api-1")
			require.NoError(t, err)
			inst.Status = types.InstanceStatusTerminating
			require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
			sr.noAnswer, sr.mute = errors.New("no such file"), "api-1"
			require.NoError(t, r.reconcileService(ctx, svc))
			require.NoError(t, r.reconcileService(ctx, svc))
			got, err := st.GetInstanceByID(ctx, "default", "api-1")
			require.NoError(t, err)
			assert.Equal(t, types.InstanceStatusDeleted, got.Status)
			assert.Len(t, liveInstances(t, ctx, st), 3)
		})
	}
}

// An init step's container that couldn't be removed is listed under the same
// instance as the one that runs.
func TestReconcile_DoesNotTakeAnInitStepForTheInstance(t *testing.T) {
	ctx, _, sr, r, svc := repairFixture(t, true)
	sr.stale = map[string]string{}
	sr.CreatedInstances = nil
	sr.noAnswer, sr.mute = errors.New("timeout"), "api-1"
	left := *sr.Instances["api-1"]
	left.ContainerID, left.Status = "init", types.InstanceStatusStopped
	sr.Instances["api-1"] = &left
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Empty(t, sr.CreatedInstances)
	assert.Zero(t, sr.stops)
}

func TestReconcile_ReplacesNoStaleOneWhileAnotherWaits(t *testing.T) {
	ctx, st, sr, r, svc := repairFixture(t, false)
	svc.Ports[0].HostPort = 8080
	svc.Scale, svc.Metadata.Generation = 4, 2
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	sr.CreatedInstances = nil
	sr.onList = func() error { return errors.New("daemon busy") }
	require.NoError(t, r.reconcileService(ctx, svc))
	after := reload(t, ctx, st, svc)
	assert.Equal(t, types.ServiceStatusDeploying, after.Status)
	assert.Zero(t, after.Metadata.ObservedGeneration)
	assert.Empty(t, sr.CreatedInstances)
}

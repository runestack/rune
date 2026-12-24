package reconciler

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/orchestrator/health"
	"github.com/runestack/rune/pkg/orchestrator/queue"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleServices is n services, each with one stale instance named s<i>-0.
func staleServices(t *testing.T, n int) (context.Context, *store.TestStore, *staleRunner, *Reconciler, []*types.Service) {
	t.Helper()
	ctx, st, tr, r := updateFixture(t)
	r.queue = queue.New("test", queue.DefaultRateLimiter())
	sr := &staleRunner{TestRunner: tr, stale: map[string]string{}}
	useRunner(r, st, sr)
	var services []*types.Service
	for i := range n {
		name := fmt.Sprintf("s%d", i)
		svc := &types.Service{ID: name, Name: name, Namespace: "default", Image: "app:v1", Scale: 1,
			Runtime: types.RuntimeTypeContainer, Metadata: &types.ServiceMetadata{Generation: 1, TemplateGeneration: 1}}
		require.NoError(t, st.CreateService(ctx, svc))
		seedInstance(t, ctx, st, tr, svc, name+"-0", 1, time.Minute)
		sr.stale[name+"-0"] = "no DNS"
		services = append(services, svc)
	}
	return ctx, st, sr, r, services
}

func reconcileAll(t *testing.T, ctx context.Context, r *Reconciler, services []*types.Service) {
	t.Helper()
	for _, svc := range services {
		require.NoError(t, r.reconcileService(ctx, svc))
	}
}

// notServing names the services that are down.
func notServing(ctx context.Context, r *Reconciler, services []*types.Service) (down []string) {
	for _, svc := range services {
		if !r.isServing(ctx, "default/"+svc.Name) {
			down = append(down, svc.Name)
		}
	}
	return down
}

// Every container on a node can be stale at once. Each service has a single
// replica, so repairing them all together would take the whole node down.
func TestRepairs_OneServiceAtATime(t *testing.T) {
	ctx, st, sr, r, services := staleServices(t, 8)
	for left := 7; left >= 0; left-- {
		reconcileAll(t, ctx, r, services)
		reconcileAll(t, ctx, r, services)
		assert.Equal(t, left, staleLeft(t, ctx, st, sr))
		assert.Len(t, notServing(ctx, r, services), 1)
		settle(t, ctx, st, sr)
	}
}

// One that never becomes ready holds the others up only for a while, and its
// own turn doesn't come round again until it has had time to recover.
func TestRepairs_MoveOnFromAServiceThatDoesNotComeBack(t *testing.T) {
	ctx, st, sr, r, services := staleServices(t, 2)
	reconcileAll(t, ctx, r, services)
	require.Equal(t, []string{"s0"}, notServing(ctx, r, services))

	r.repairs.until = time.Now()
	reconcileAll(t, ctx, r, services)
	require.Zero(t, staleLeft(t, ctx, st, sr))

	settle(t, ctx, st, sr)
	assert.NotEmpty(t, r.takeRepairTurn(ctx, services[0]), "it just failed")
	assert.Empty(t, r.repairs.holder)
	r.repairs.notBefore["default/s0"] = time.Now()
	assert.Empty(t, r.takeRepairTurn(ctx, services[0]))
}

// Until the old instance is marked as leaving, its service still looks fine.
func TestRepairs_AServiceBeingTornDownHasNotFinished(t *testing.T) {
	ctx, _, _, r, services := staleServices(t, 2)
	require.Empty(t, r.takeRepairTurn(ctx, services[0]))
	assert.NotEmpty(t, r.takeRepairTurn(ctx, services[1]))
	r.repairs.replaced(services[0], true)
	assert.Empty(t, r.takeRepairTurn(ctx, services[1]))
}

func TestRepairs_DoNotWaitForAServiceThatIsGone(t *testing.T) {
	for name, remove := range map[string]func(*types.Service){
		"being deleted": func(svc *types.Service) {
			now := time.Now()
			svc.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now}
		},
		"scaled to zero": func(svc *types.Service) { svc.Scale = 0 },
		"deleted":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, _, r, services := staleServices(t, 2)
			require.NoError(t, r.reconcileService(ctx, services[0]))
			if remove == nil {
				require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "s0"))
			} else {
				remove(services[0])
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "s0", services[0]))
			}
			assert.Empty(t, r.takeRepairTurn(ctx, services[1]))
		})
	}
}

func TestRepairs_WaitingServicesAreLookedAtAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _, _, r, services := staleServices(t, 3)
		for range 5 { // a service is reconciled for other reasons too
			reconcileAll(t, ctx, r, services)
		}
		require.Zero(t, r.queue.Len())
		time.Sleep(repairPoll)
		synctest.Wait()
		var queued []string
		for r.queue.Len() > 0 {
			key, _ := r.queue.Get()
			queued = append(queued, key)
			r.queue.Done(key)
		}
		// s0's replacement leaving its ready window wakes s0 as well.
		assert.ElementsMatch(t, []string{"default/s0", "default/s1", "default/s2"}, queued)
		assert.Empty(t, r.repairs.waiting)
	})
}

// A container that could not be stopped may still be writing to its volume,
// so nothing may be started next to it.
func TestRepairs_KeepAnInstanceThatCannotBeRemoved(t *testing.T) {
	for _, stateful := range []bool{false, true} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, stateful)
			svc.Health = &types.HealthCheck{Readiness: &types.Probe{Type: "http", Path: "/", Port: 8080}}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
			events := &recordingEventLog{}
			r.SetEventLog(events)
			before := liveInstances(t, ctx, st)
			sr.stuck = true
			hc := r.healthController.(*health.FakeController)
			for pass := range 2 {
				require.NoError(t, r.reconcileService(ctx, svc))
				if pass == 0 {
					added := hc.AddedInstances()
					assert.Equal(t, hc.RemovedInstanceIDs()[0], added[len(added)-1].Instance.ID, "nothing checks its health")
				}
				after := liveInstances(t, ctx, st)
				require.ElementsMatch(t, instanceIDs(before), instanceIDs(after))
				for _, inst := range after {
					assert.Equal(t, types.InstanceStatusRunning, inst.Status)
				}
			}
			require.Len(t, hc.RemovedInstanceIDs(), 1, "tried again at once")
			assert.Zero(t, events.countOf(eventInstanceRetired))

			sr.stuck = false
			r.repairs.notBefore = nil
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Equal(t, 2, staleLeft(t, ctx, st, sr))
		})
	}
}

// A held-back instance looks healthy, so the log has to say it isn't fine.
func TestRepairs_RecordWhyAnInstanceIsHeldBack(t *testing.T) {
	ctx, st, _, r, services := staleServices(t, 2)
	services[0].EnvFrom = []types.EnvFromSource{{SecretName: "gone", Namespace: "default"}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "s0", services[0]))
	reconcileAll(t, ctx, r, services)
	assert.Contains(t, r.repairs.held["default/s0"]["s0-0"], "no DNS")
	assert.Contains(t, r.repairs.held["default/s0"]["s0-0"], "gone")
	assert.Empty(t, r.repairs.held["default/s1"], "it was replaced")

	services[0].EnvFrom = nil
	services[0].Dependencies = []types.DependencyRef{{Service: "absent", Namespace: "default"}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", "s0", services[0]))
	reconcileAll(t, ctx, r, services[:1])
	assert.Contains(t, r.repairs.held["default/s0"]["s0-0"], "dependencies")

	require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "s0"))
	require.NoError(t, r.syncService(ctx, "default/s0"))
	assert.NotContains(t, r.repairs.held, "default/s0")
}

func TestRepairs_RecordAnInstanceHeldBackByItsSiblings(t *testing.T) {
	ctx, st, _, r, svc := repairFixture(t, false)
	inst, err := st.GetInstanceByID(ctx, "default", "api-0")
	require.NoError(t, err)
	inst.Status = types.InstanceStatusStalled
	inst.ContainerEverCreatedAt = nil
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	require.NoError(t, r.reconcileService(ctx, svc))
	assert.Contains(t, r.repairs.held["default/api"]["api-1"], "not all other instances")
	assert.Contains(t, r.repairs.held["default/api"]["api-2"], "not all other instances")
}

// Only a container that may still run is a reason to create nothing. The
// record of any other is gone, so the service would be down with its turn over.
func TestRepairs_ContinueAfterAPartlyFailedTeardown(t *testing.T) {
	ctx, st, sr, r, services := staleServices(t, 2)
	sr.unremovable = true
	reconcileAll(t, ctx, r, services)
	assert.Equal(t, 1, staleLeft(t, ctx, st, sr))
	assert.Len(t, liveInstances(t, ctx, st), 2)
	assert.Equal(t, []string{"s0"}, notServing(ctx, r, services))
	assert.Empty(t, r.repairs.notBefore)
	assert.Less(t, time.Until(r.repairs.until), repairTurnLimit, "the drain no longer counts")
}

// Draining can take an hour. It must not use up the time to become ready, but
// a teardown that hangs must not block the others for good either.
func TestRepairs_TheLimitStartsOnceTheOldInstanceIsGone(t *testing.T) {
	ctx, _, _, r, services := staleServices(t, 2)
	drain := 3600
	services[0].DrainSeconds = &drain
	require.Empty(t, r.takeRepairTurn(ctx, services[0]))
	assert.WithinDuration(t, time.Now().Add(time.Hour+repairTurnLimit), r.repairs.until, time.Minute)
	assert.Contains(t, r.takeRepairTurn(ctx, services[1]), "waiting for other services")
	r.repairs.tornDown(services[0])
	assert.WithinDuration(t, time.Now().Add(repairTurnLimit), r.repairs.until, time.Minute)

	r.repairs.until = time.Now()
	require.Empty(t, r.takeRepairTurn(ctx, services[1]), "s0 hangs")
	until := r.repairs.until
	r.repairs.tornDown(services[0])
	r.repairs.replaced(services[0], true)
	assert.Equal(t, "default/s1", r.repairs.holder)
	assert.True(t, r.repairs.replacing)
	assert.Equal(t, until, r.repairs.until)
}

// A service that fails hours after its repair didn't fail because of it.
func TestRepairs_TheTurnEndsWithoutAnyoneWaiting(t *testing.T) {
	ctx, st, sr, r, services := staleServices(t, 1)
	reconcileAll(t, ctx, r, services)
	require.Equal(t, "default/s0", r.repairs.holder)
	settle(t, ctx, st, sr)
	reconcileAll(t, ctx, r, services)
	assert.Empty(t, r.repairs.holder)
}

// Each change of turn would otherwise log a line for every service that waits.
func TestRepairs_LogWaitingOnce(t *testing.T) {
	ctx, st, sr, r, services := staleServices(t, 3)
	reconcileAll(t, ctx, r, services)
	why := r.repairs.held["default/s2"]["s2-0"]
	require.Contains(t, why, "waiting")
	settle(t, ctx, st, sr)
	reconcileAll(t, ctx, r, services)
	require.Equal(t, 1, staleLeft(t, ctx, st, sr), "s1 had its turn")
	assert.Equal(t, why, r.repairs.held["default/s2"]["s2-0"])
}

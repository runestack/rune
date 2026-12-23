package scaling

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// The newest request for a service's scale wins, whatever is still pending
// when it arrives.

func newestTestService(scale int) *types.Service {
	return &types.Service{ID: "web-id", Name: "web", Namespace: "default", Scale: scale,
		Metadata: &types.ServiceMetadata{Generation: 1}}
}

// startScaling creates a store holding web at scale, and a running controller.
func startScaling(t *testing.T, scale int) (*store.TestStore, Controller) {
	t.Helper()
	st := store.NewTestStore()
	require.NoError(t, st.Create(context.Background(), types.ResourceTypeService, "default", "web", newestTestService(scale)))
	c := NewController(st, log.NewTestLogger())
	require.NoError(t, c.Start(context.Background()))
	return st, c
}

func scaleTo(t *testing.T, c Controller, from, target int, gradual bool) {
	t.Helper()
	require.NoError(t, c.CreateScalingOperation(context.Background(), newestTestService(from), types.ScalingOperationParams{
		CurrentScale: from, TargetScale: target, StepSize: 1, IntervalSeconds: 5, IsGradual: gradual}))
}

func requireCancelled(t *testing.T, st *store.TestStore, target int, reason string) {
	t.Helper()
	var ops []types.ScalingOperation
	require.NoError(t, st.List(context.Background(), types.ResourceTypeScalingOperation, "default", &ops))
	for _, op := range ops {
		if op.TargetScale == target {
			require.Equal(t, types.ScalingOperationStatusCancelled, op.Status, op.FailureReason)
			require.Contains(t, op.FailureReason, reason)
			return
		}
	}
	t.Fatalf("no operation to scale to %d", target)
}

// While a gradual 5 → 0 stands at 3, a request for 3 (or any other scale) is
// where the service stays.
func TestScaling_ARequestDuringAGradualOneWins(t *testing.T) {
	for _, target := range []int{3, 1} {
		synctest.Test(t, func(t *testing.T) {
			st, c := startScaling(t, 5)
			scaleTo(t, c, 5, 0, true)
			time.Sleep(6 * time.Second) // the first step at once, the second after 5s
			require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))

			scaleTo(t, c, 3, target, false)
			time.Sleep(time.Minute)
			c.Stop()
			require.Equal(t, target, scalingTestScale(t, st, "default", "web"))
			requireCancelled(t, st, 0, "superseded by a later request to scale to")
			require.True(t, noScalingOpsInProgress(t, st, "default"))
			var ops []types.ScalingOperation
			require.NoError(t, st.List(context.Background(), types.ResourceTypeScalingOperation, "default", &ops))
			for _, op := range ops {
				if op.TargetScale == target {
					requireSupersededBy(t, st, 0, op.ID)
				}
			}
		})
	}
}

func requireSupersededBy(t *testing.T, st *store.TestStore, target int, id string) {
	t.Helper()
	var ops []types.ScalingOperation
	require.NoError(t, st.List(context.Background(), types.ResourceTypeScalingOperation, "default", &ops))
	for _, op := range ops {
		if op.TargetScale == target {
			require.Equal(t, id, op.SupersededBy)
			return
		}
	}
	t.Fatalf("no operation to scale to %d", target)
}

// An operation of an earlier service with the name, left pending, does not
// stand in the way of a request for the service that replaced it.
func TestScaling_AnEarlierServicesOperationDoesNotSupersede(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterWatch{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		st.then = func() { // after recovery has listed the operations
			require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "old", &types.ScalingOperation{
				ID: "old", Namespace: "default", ServiceName: "web", ServiceID: "old", TargetScale: 0,
				StartTime: time.Now().Add(time.Hour), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))
		}
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		synctest.Wait()
		scaleTo(t, c, 1, 3, false)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 3, scalingTestScale(t, st.TestStore, "default", "web"))
	})
}

// A cast or release that changes the scale stops a gradual operation.
func TestScaling_AGradualOperationStopsWhenSomethingElseScales(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startScaling(t, 5)
		scaleTo(t, c, 5, 0, true)
		time.Sleep(6 * time.Second)
		var svc types.Service
		require.NoError(t, st.UpdateFunc(context.Background(), types.ResourceTypeService, "default", "web", &svc, func() error {
			svc.Scale = 4
			svc.Metadata.Generation++
			return nil
		}))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 4, scalingTestScale(t, st, "default", "web"))
		requireCancelled(t, st, 0, "the scale was changed to 4 by another request")
	})
}

// A restart cancels a stop that has not finished: one not yet applied, and a
// gradual one part way, whose steps it undoes. It leaves an operation to
// another scale alone.
func TestScaling_CancelPendingStops(t *testing.T) {
	t.Run("not yet applied", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			st := store.NewTestStore()
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
			require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "stop", &types.ScalingOperation{
				ID: "stop", Namespace: "default", ServiceName: "web", ServiceID: "web-id", CurrentScale: 1, TargetScale: 0,
				StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))
			c := NewController(st, log.NewTestLogger())
			require.NoError(t, c.CancelPendingStops(ctx, "default", "web"))
			require.NoError(t, c.Start(ctx))
			time.Sleep(time.Minute)
			c.Stop()
			require.Equal(t, 1, scalingTestScale(t, st, "default", "web"))
			requireCancelled(t, st, 0, "superseded by a restart")
		})
	})
	t.Run("gradual, part way", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st, c := startScaling(t, 5)
			scaleTo(t, c, 5, 0, true)
			time.Sleep(6 * time.Second)
			require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
			require.NoError(t, c.CancelPendingStops(context.Background(), "default", "web"))
			time.Sleep(time.Minute)
			c.Stop()
			require.Equal(t, 5, scalingTestScale(t, st, "default", "web"))
			requireCancelled(t, st, 0, "superseded by a restart")
		})
	})
	t.Run("gradual, not started", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Scaled down to 3 by a cast since it was at 5: nothing to undo.
			ctx := context.Background()
			st := store.NewTestStore()
			svc := newestTestService(3)
			svc.Metadata.LastNonZeroScale = 5
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", svc))
			require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "stop", &types.ScalingOperation{
				ID: "stop", Namespace: "default", ServiceName: "web", ServiceID: "web-id", CurrentScale: 3, TargetScale: 0,
				StepSize: 1, Interval: 5, StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeGradual}))
			c := NewController(st, log.NewTestLogger())
			require.NoError(t, c.CancelPendingStops(ctx, "default", "web"))
			require.NoError(t, c.Start(ctx))
			time.Sleep(time.Minute)
			c.Stop()
			require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
		})
	})
	t.Run("gradual, part way, then cast lower", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st, c := startScaling(t, 5)
			scaleTo(t, c, 5, 0, true)
			time.Sleep(6 * time.Second)
			setScale(t, st, 2) // a cast, which takes no lock
			require.NoError(t, c.CancelPendingStops(context.Background(), "default", "web"))
			time.Sleep(time.Minute)
			c.Stop()
			require.Equal(t, 2, scalingTestScale(t, st, "default", "web"))
		})
	})
	t.Run("gradual, part way, service replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			st, c := startScaling(t, 5)
			scaleTo(t, c, 5, 0, true)
			time.Sleep(6 * time.Second)
			c.Stop() // the replacement is not scaled by the old operation
			other := newestTestService(3)
			other.ID = "other-id"
			other.Metadata.LastNonZeroScale = 5
			require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "web"))
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", other))
			require.NoError(t, c.CancelPendingStops(ctx, "default", "web"))
			require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
		})
	})
	t.Run("gradual, part way, service being deleted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			st, c := startScaling(t, 5)
			scaleTo(t, c, 5, 0, true)
			time.Sleep(6 * time.Second)
			var svc types.Service
			require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &svc, func() error {
				now := time.Now()
				svc.Metadata.DeletionTimestamp = &now
				return nil
			}))
			require.NoError(t, c.CancelPendingStops(ctx, "default", "web"))
			c.Stop()
			require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
		})
	})
	t.Run("to another scale", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			st, c := startScaling(t, 0)
			scaleTo(t, c, 0, 5, true)
			time.Sleep(6 * time.Second)
			require.NoError(t, c.CancelPendingStops(context.Background(), "default", "web"))
			time.Sleep(time.Minute)
			c.Stop()
			require.Equal(t, 5, scalingTestScale(t, st, "default", "web"))
		})
	})
}

// At the next start, including the first after an upgrade, only a service's
// newest request resumes, and a gradual one only where its own steps left the
// service.
func TestScaling_RecoveryResumesOnlyTheNewestRequest(t *testing.T) {
	type stored struct {
		target, from int
		mode         types.ScalingMode
		status       types.ScalingOperationStatus
		serviceID    string
	}
	inProgress, completed := types.ScalingOperationStatusInProgress, types.ScalingOperationStatusCompleted
	gradual, immediate := types.ScalingModeGradual, types.ScalingModeImmediate
	for name, tc := range map[string]struct {
		scale     int
		ops       []stored // oldest first
		want      int
		cancelled int // target of the operation that must not resume, or -1
		reason    string
	}{
		"a later request completed": {5, []stored{{0, 5, gradual, inProgress, ""}, {5, 3, immediate, completed, ""}}, 5, 0,
			"superseded by a later request to scale to 5"},
		"two pending, down then up": {1, []stored{{0, 1, immediate, inProgress, ""}, {1, 1, immediate, inProgress, ""}}, 1, 0,
			"superseded by a later request to scale to 1"},
		"two pending, up then down": {1, []stored{{2, 1, immediate, inProgress, ""}, {0, 1, immediate, inProgress, ""}}, 0, 2,
			"superseded by a later request to scale to 0"},
		"scaled since by something else": {9, []stored{{0, 5, gradual, inProgress, ""}}, 9, 0,
			"the scale was changed to 9 by another request"},
		"where its own step left it": {4, []stored{{0, 5, gradual, inProgress, ""}}, 0, -1, ""},
		"a later one of an earlier service with the name": {1,
			[]stored{{3, 1, immediate, inProgress, "web-id"}, {0, 1, immediate, inProgress, "old"}}, 3, -1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				st := store.NewTestStore()
				require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(tc.scale)))
				start := time.Now().Add(-time.Minute)
				for i, s := range tc.ops {
					id := "op-" + string(rune('a'+i))
					require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", id, &types.ScalingOperation{
						ID: id, Namespace: "default", ServiceName: "web", ServiceID: s.serviceID, CurrentScale: s.from, TargetScale: s.target,
						StepSize: 1, Interval: 5, StartTime: start.Add(time.Duration(i) * time.Second), Status: s.status, Mode: s.mode}))
				}
				c := NewController(st, log.NewTestLogger())
				require.NoError(t, c.Start(ctx))
				time.Sleep(time.Minute)
				c.Stop()
				require.Equal(t, tc.want, scalingTestScale(t, st, "default", "web"))
				require.True(t, noScalingOpsInProgress(t, st, "default"))
				if tc.cancelled >= 0 {
					requireCancelled(t, st, tc.cancelled, tc.reason)
				}
			})
		})
	}
}

// A cast landing between a step's read of the service and its write.
func TestScaling_AGradualStepDoesNotOverwriteAConcurrentScale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterGet{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(5)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		scaleTo(t, c, 5, 0, true)
		time.Sleep(6 * time.Second)
		cast := func() {
			var svc types.Service
			require.NoError(t, st.TestStore.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &svc, func() error {
				svc.Scale = 4
				return nil
			}))
		}
		st.then.Store(&cast) // at the next step's read
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 4, scalingTestScale(t, st.TestStore, "default", "web"))
		requireCancelled(t, st.TestStore, 0, "the scale was changed to 4 by another request")
	})
}

// afterWatch runs then once, when the controller opens its watch: after it
// has listed the operations to recover, before it recovers them.
type afterWatch struct {
	*store.TestStore
	then func()
}

func (s *afterWatch) Watch(ctx context.Context, rt types.ResourceType, ns string) (<-chan store.WatchEvent, error) {
	if s.then != nil {
		s.then()
		s.then = nil
	}
	return s.TestStore.Watch(ctx, rt, ns)
}

// A restart in the moment the controller starts.
func TestScaling_RecoveryDoesNotResumeAnOperationCancelledSince(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterWatch{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "stop", &types.ScalingOperation{
			ID: "stop", Namespace: "default", ServiceName: "web", ServiceID: "web-id", CurrentScale: 1, TargetScale: 0,
			StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))
		c := NewController(st, log.NewTestLogger())
		st.then = func() { require.NoError(t, c.CancelPendingStops(ctx, "default", "web")) }
		require.NoError(t, c.Start(ctx))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 1, scalingTestScale(t, st.TestStore, "default", "web"))
		requireCancelled(t, st.TestStore, 0, "superseded by a restart")
	})
}

// A request for the current scale arriving while a step is under way: the
// step must not land after the request has cancelled it.
func TestScaling_ARequestWaitsForAStepUnderWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterGet{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(5)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		scaleTo(t, c, 5, 0, true)
		time.Sleep(6 * time.Second)
		require.Equal(t, 3, scalingTestScale(t, st.TestStore, "default", "web"))
		request := func() { // at the next step's read of the service
			scaleTo(t, c, 3, 3, false)
			time.Sleep(time.Second)
		}
		st.then.Store(&request)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 3, scalingTestScale(t, st.TestStore, "default", "web"))
	})
}

// afterGetOp runs then once, right after the operation named id is read.
type afterGetOp struct {
	*store.TestStore
	id   string
	then func()
}

func (s *afterGetOp) Get(ctx context.Context, rt types.ResourceType, ns, name string, out interface{}) error {
	err := s.TestStore.Get(ctx, rt, ns, name, out)
	if rt == types.ResourceTypeScalingOperation && name == s.id && s.then != nil {
		then := s.then
		s.then = nil
		then()
	}
	return err
}

// A request arriving while recovery is applying an older one waits for it.
func TestScaling_ARequestWaitsForRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterGetOp{TestStore: store.NewTestStore(), id: "stop"}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "stop", &types.ScalingOperation{
			ID: "stop", Namespace: "default", ServiceName: "web", ServiceID: "web-id", CurrentScale: 1, TargetScale: 0,
			StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))
		c := NewController(st, log.NewTestLogger())
		st.then = func() { // as recovery reads the operation again
			scaleTo(t, c, 1, 2, false)
			time.Sleep(time.Second)
		}
		require.NoError(t, c.Start(ctx))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 2, scalingTestScale(t, st.TestStore, "default", "web"))
	})
}

// A restart of one service leaves another's stop alone.
func TestScaling_CancelPendingStopsKeepsToItsService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, c := startScaling(t, 1)
		api := &types.Service{ID: "api-id", Name: "api", Namespace: "default", Scale: 5, Metadata: &types.ServiceMetadata{Generation: 1}}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "api", api))
		require.NoError(t, c.CreateScalingOperation(ctx, api, types.ScalingOperationParams{
			CurrentScale: 5, TargetScale: 0, StepSize: 1, IntervalSeconds: 5, IsGradual: true}))
		time.Sleep(6 * time.Second)
		require.NoError(t, c.CancelPendingStops(ctx, "default", "web"))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 0, scalingTestScale(t, st, "default", "api"))
	})
}

// failingList fails listing scaling operations while fail is set.
type failingList struct {
	*store.TestStore
	fail atomic.Bool
}

func (s *failingList) List(ctx context.Context, rt types.ResourceType, ns string, out interface{}) error {
	if rt == types.ResourceTypeScalingOperation && s.fail.Load() {
		return errors.New("store unavailable")
	}
	return s.TestStore.List(ctx, rt, ns, out)
}

// An operation that cannot be started ends as failed, so a waiting CLI hears.
func TestScaling_AnOperationThatCannotStartFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &failingList{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		synctest.Wait()
		st.fail.Store(true)
		scaleTo(t, c, 1, 2, false)
		time.Sleep(time.Second)
		st.fail.Store(false)
		c.Stop()
		requireOneFailed(t, st.TestStore, "failed to supersede earlier requests")
	})
}

func setScale(t *testing.T, st *store.TestStore, scale int) {
	t.Helper()
	var svc types.Service
	require.NoError(t, st.UpdateFunc(context.Background(), types.ResourceTypeService, "default", "web", &svc, func() error {
		svc.Scale = scale
		return nil
	}))
}

// A restart while a step is under way waits for it, so the step cannot land
// after the restart brought the service back.
func TestScaling_CancelPendingStopsWaitsForAStepUnderWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterGet{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(5)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		scaleTo(t, c, 5, 0, true)
		time.Sleep(6 * time.Second)
		restart := func() { // at the next step's read of the service
			go func() { _ = c.CancelPendingStops(ctx, "default", "web") }()
			time.Sleep(time.Second)
		}
		st.then.Store(&restart)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 5, scalingTestScale(t, st.TestStore, "default", "web"))
		requireCancelled(t, st.TestStore, 0, "superseded by a restart")
	})
}

// cancelOnRead cancels the operation named id, as a restart would, and then
// fails to read it.
type cancelOnRead struct {
	*store.TestStore
	id string
}

func (s *cancelOnRead) Get(ctx context.Context, rt types.ResourceType, ns, name string, out interface{}) error {
	if rt != types.ResourceTypeScalingOperation || name != s.id {
		return s.TestStore.Get(ctx, rt, ns, name, out)
	}
	var op types.ScalingOperation
	if err := s.TestStore.UpdateFunc(ctx, rt, ns, name, &op, func() error {
		op.Status = types.ScalingOperationStatusCancelled
		return nil
	}); err != nil {
		return err
	}
	return errors.New("store unavailable")
}

// An operation a restart cancelled stays cancelled when it then fails to start.
func TestScaling_ACancelledOperationStaysCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &cancelOnRead{TestStore: store.NewTestStore(), id: "stop"}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		require.NoError(t, c.CreateScalingOperation(ctx, newestTestService(1), types.ScalingOperationParams{
			ID: "stop", CurrentScale: 1, TargetScale: 0}))
		time.Sleep(time.Second)
		c.Stop()
		var op types.ScalingOperation
		require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeScalingOperation, "default", "stop", &op))
		require.Equal(t, types.ScalingOperationStatusCancelled, op.Status, op.FailureReason)
	})
}

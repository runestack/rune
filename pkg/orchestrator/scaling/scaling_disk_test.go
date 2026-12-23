package scaling

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestGradualScaling_GoesOnAfterTheDiskWasFull(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	ctx := context.Background()
	service := &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "nginx", Scale: 5}
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", service))
	c := NewController(st, log.NewTestLogger())
	require.NoError(t, c.Start(ctx))
	defer c.Stop()
	time.Sleep(200 * time.Millisecond) // recovery at the start would take the new operation for an old one
	scale := func() int {
		var s types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &s))
		return s.Scale
	}

	require.NoError(t, c.CreateScalingOperation(ctx, service, types.ScalingOperationParams{
		CurrentScale: 5, TargetScale: 0, StepSize: 1, IntervalSeconds: 1, IsGradual: true,
	}))
	require.Eventually(t, func() bool { return scale() < 5 }, 5*time.Second, 5*time.Millisecond)
	free.Store(100)
	time.Sleep(2500 * time.Millisecond) // at least one step is due
	require.NotZero(t, scale())
	free.Store(2000)
	require.Eventually(t, func() bool { return scale() == 0 }, 15*time.Second, 50*time.Millisecond)
}

// rescaledStore has the service scaled by someone else while a step waits.
type rescaledStore struct {
	*store.TestStore
	scale int
}

func (s rescaledStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeService {
		var svc types.Service
		if err := s.TestStore.UpdateFunc(ctx, rt, ns, name, &svc, func() error { svc.Scale = s.scale; return nil }); err != nil {
			return err
		}
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A step that finds the service scaled by someone else stops: the later
// request wins, however long the step waited.
func TestGradualScaling_StopsWhenScaledMeanwhile(t *testing.T) {
	ctx := context.Background()
	st := rescaledStore{store.NewTestStore(), 20}
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", &types.Service{Name: "web", Namespace: "default", Scale: 9}))
	op := &types.ScalingOperation{ID: "op", Namespace: "default", ServiceName: "web", CurrentScale: 10, TargetScale: 1, StepSize: 1,
		Mode: types.ScalingModeGradual, Status: types.ScalingOperationStatusInProgress}
	require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "op", op))
	c := NewController(st, log.NewTestLogger()).(*scalingController)
	expect := 9
	require.NoError(t, c.processScalingStep(ctx, op, &expect))
	var svc types.Service
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &svc))
	require.Equal(t, 20, svc.Scale)
	require.NoError(t, st.Get(ctx, types.ResourceTypeScalingOperation, "default", "op", op))
	require.Equal(t, types.ScalingOperationStatusCancelled, op.Status)
}

// startOnFullDisk starts a gradual 5 → 0 and fills the disk once it stands at
// 3. The test store's own writes go on: only the controller waits.
func startOnFullDisk(t *testing.T) (*store.TestStore, Controller, *atomic.Uint64) {
	t.Helper()
	free := &atomic.Uint64{}
	free.Store(2000)
	st, c := startScaling(t, 5)
	st.SetDiskGuard(store.NewTestDiskGuard(free))
	scaleTo(t, c, 5, 0, true)
	time.Sleep(6 * time.Second)
	require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
	free.Store(100)
	time.Sleep(10 * time.Second) // the next steps wait for space
	require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
	return st, c, free
}

// A step waiting for space holds no lock: a restart goes ahead, and the step
// writes nothing once space is back.
func TestGradualScaling_AStepWaitingForSpaceHoldsNoLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c, free := startOnFullDisk(t)
		done := make(chan error, 1)
		go func() { done <- c.CancelPendingStops(context.Background(), "default", "web") }()
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			t.Fatal("the restart waited for the step")
		}
		free.Store(2000)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 5, scalingTestScale(t, st, "default", "web"))
		requireCancelled(t, st, 0, "superseded by a restart")
	})
}

// A request made while a step waits for space wins once there is room.
func TestGradualScaling_ARequestMadeWhileTheDiskIsFullWins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c, free := startOnFullDisk(t)
		scaleTo(t, c, 3, 4, false)
		time.Sleep(5 * time.Second)
		free.Store(2000)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 4, scalingTestScale(t, st, "default", "web"))
		requireCancelled(t, st, 0, "superseded by a later request")
	})
}

// refuseOnce refuses one write of the service, as the store does when the disk
// fills up between the wait for space and the write.
type refuseOnce struct {
	*store.TestStore
	armed atomic.Bool
}

func (s *refuseOnce) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeService && s.armed.Swap(false) {
		return fmt.Errorf("update service: %w", store.ErrDiskSpace)
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A step whose write is refused for space neither fails nor stops: it is taken
// again.
func TestGradualScaling_ARefusedStepIsTakenAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &refuseOnce{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(3)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		scaleTo(t, c, 3, 0, true)
		time.Sleep(time.Second)
		st.armed.Store(true)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 0, scalingTestScale(t, st.TestStore, "default", "web"))
	})
}

func TestImmediateScaling_ARefusedWriteIsMadeAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &refuseOnce{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(3)))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		synctest.Wait()
		st.armed.Store(true)
		scaleTo(t, c, 3, 1, false)
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 1, scalingTestScale(t, st.TestStore, "default", "web"))
	})
}

// refuseNext refuses the next write of one resource type, as the store does
// when the disk fills up after the API's own check.
type refuseNext struct {
	*store.TestStore
	rt atomic.Pointer[types.ResourceType]
}

func (s *refuseNext) refuse(rt types.ResourceType) { s.rt.Store(&rt) }

func (s *refuseNext) refused(rt types.ResourceType) bool {
	if p := s.rt.Load(); p != nil && *p == rt {
		return s.rt.CompareAndSwap(p, nil)
	}
	return false
}

func (s *refuseNext) Update(ctx context.Context, rt types.ResourceType, ns, name string, v interface{}, opts ...store.UpdateOption) error {
	if s.refused(rt) {
		return fmt.Errorf("update: %w", store.ErrDiskSpace)
	}
	return s.TestStore.Update(ctx, rt, ns, name, v, opts...)
}

func (s *refuseNext) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if s.refused(rt) {
		return fmt.Errorf("update: %w", store.ErrDiskSpace)
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// startStop has a gradual 5 → 0 stand at 3.
func startStop(t *testing.T) (*refuseNext, Controller) {
	t.Helper()
	ctx := context.Background()
	st := &refuseNext{TestStore: store.NewTestStore()}
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(5)))
	c := NewController(st, log.NewTestLogger())
	require.NoError(t, c.Start(ctx))
	scaleTo(t, c, 5, 0, true)
	time.Sleep(6 * time.Second)
	require.Equal(t, 3, scalingTestScale(t, st.TestStore, "default", "web"))
	return st, c
}

// A restart whose cancel is refused leaves no stop frozen in progress.
func TestCancelPendingStops_ARefusedCancelFreezesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startStop(t)
		st.refuse(types.ResourceTypeScalingOperation)
		require.ErrorIs(t, c.CancelPendingStops(context.Background(), "default", "web"), store.ErrDiskSpace)
		time.Sleep(time.Minute)
		c.Stop()
		var ops []types.ScalingOperation
		require.NoError(t, st.List(context.Background(), types.ResourceTypeScalingOperation, "default", &ops))
		require.Len(t, ops, 1)
		require.NotEqual(t, types.ScalingOperationStatusInProgress, ops[0].Status)
	})
}

// A restart whose undo is refused can be made again, and then brings the
// service back.
func TestCancelPendingStops_ARefusedUndoCanBeRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startStop(t)
		st.refuse(types.ResourceTypeService)
		require.ErrorIs(t, c.CancelPendingStops(context.Background(), "default", "web"), store.ErrDiskSpace)
		require.NoError(t, c.CancelPendingStops(context.Background(), "default", "web"))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 5, scalingTestScale(t, st.TestStore, "default", "web"))
		requireCancelled(t, st.TestStore, 0, "superseded by a restart")
	})
}

// fillOnRead fills the disk when a step reads the service: after its wait for
// space, under the lock and before its writes.
type fillOnRead struct {
	*store.BadgerStore
	free  *atomic.Uint64
	armed atomic.Bool
}

func (s *fillOnRead) Get(ctx context.Context, rt types.ResourceType, ns, name string, out interface{}) error {
	if rt == types.ResourceTypeService && s.armed.Swap(false) {
		s.free.Store(100)
	}
	return s.BadgerStore.Get(ctx, rt, ns, name, out)
}

// A step whose disk fills up under the lock leaves it instead of waiting there.
func TestGradualScaling_SpaceRunningOutUnderTheLockHoldsNothingUp(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := &fillOnRead{BadgerStore: store.OpenTestBadgerStore(t, &free), free: &free}
	ctx := context.Background()
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(5)))
	c := NewController(st, log.NewTestLogger())
	require.NoError(t, c.Start(ctx))
	defer c.Stop()
	time.Sleep(200 * time.Millisecond) // recovery at the start would take the new operation for an old one
	require.NoError(t, c.CreateScalingOperation(ctx, newestTestService(5), types.ScalingOperationParams{
		CurrentScale: 5, TargetScale: 0, StepSize: 1, IntervalSeconds: 1, IsGradual: true}))
	stepped := func() bool {
		var svc types.Service
		return st.BadgerStore.Get(ctx, types.ResourceTypeService, "default", "web", &svc) == nil && svc.Scale < 5
	}
	require.Eventually(t, stepped, 5*time.Second, 5*time.Millisecond)
	st.armed.Store(true)
	require.Eventually(t, func() bool { return !st.armed.Load() }, 5*time.Second, 5*time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- c.CancelPendingStops(ctx, "default", "web") }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the restart waited for a step's write")
	}
	free.Store(2000)
}

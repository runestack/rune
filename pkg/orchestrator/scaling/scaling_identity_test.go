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

// A scaling operation belongs to the service it was asked for, not to whichever
// one has its name, and says so when that service goes away.
func TestScaling_StopsWhenItsServiceGoesAway(t *testing.T) {
	ctx := context.Background()
	service := func(id string) *types.Service {
		return &types.Service{ID: id, Name: "web", Namespace: "default", Metadata: &types.ServiceMetadata{Generation: 1}}
	}
	remove := func(t *testing.T, st *store.TestStore) {
		require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "web"))
	}
	for name, tc := range map[string]struct {
		goAway func(t *testing.T, st *store.TestStore)
		reason string
		want   int // see scaleOrNone
	}{
		"replaced": {func(t *testing.T, st *store.TestStore) {
			remove(t, st)
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", service("new")))
		}, "created again", 0},
		"replaced, at the target already": {func(t *testing.T, st *store.TestStore) {
			remove(t, st)
			svc := service("new")
			svc.Scale = 5
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", svc))
		}, "created again", 5},
		"gone": {remove, "not found", -1},
		"being deleted": {func(t *testing.T, st *store.TestStore) {
			svc := types.Service{}
			require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &svc, func() error {
				now := time.Now()
				svc.Metadata.DeletionTimestamp = &now
				svc.Scale = 0
				return nil
			}))
		}, "being deleted", 0},
	} {
		run := func(t *testing.T, gradual, whileDown bool) {
			synctest.Test(t, func(t *testing.T) {
				st := store.NewTestStore()
				require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", service("old")))
				c := NewController(st, log.NewTestLogger())
				require.NoError(t, c.Start(ctx))
				params := types.ScalingOperationParams{TargetScale: 5, StepSize: 1, IntervalSeconds: 5, IsGradual: gradual}
				if gradual {
					require.NoError(t, c.CreateScalingOperation(ctx, service("old"), params))
					time.Sleep(6 * time.Second)
					require.Equal(t, 2, scalingTestScale(t, st, "default", "web"))
				}
				if whileDown {
					c.Stop()
					require.False(t, noScalingOpsInProgress(t, st, "default"), "a shutdown must leave it to resume")
				}
				tc.goAway(t, st)
				if whileDown {
					c = NewController(st, log.NewTestLogger())
					require.NoError(t, c.Start(ctx))
				}
				if !gradual { // asked for just before the service went away
					require.NoError(t, c.CreateScalingOperation(ctx, service("old"), params))
				}
				time.Sleep(time.Minute)
				c.Stop()

				requireOneFailed(t, st, tc.reason)
				require.Equal(t, tc.want, scaleOrNone(st))
			})
		}
		t.Run(name+"/immediate", func(t *testing.T) { run(t, false, false) })
		t.Run(name+"/gradual", func(t *testing.T) { run(t, true, false) })
		t.Run(name+"/while the server is down", func(t *testing.T) { run(t, true, true) })
	}
}

// scaleOrNone is the scale of the service with the name, -1 if there is none.
func scaleOrNone(st *store.TestStore) int {
	var svc types.Service
	if st.Get(context.Background(), types.ResourceTypeService, "default", "web", &svc) != nil {
		return -1
	}
	return svc.Scale
}

func requireOneFailed(t *testing.T, st *store.TestStore, reason string) {
	t.Helper()
	var ops []types.ScalingOperation
	require.NoError(t, st.List(context.Background(), types.ResourceTypeScalingOperation, "default", &ops))
	require.Len(t, ops, 1)
	require.Equal(t, types.ScalingOperationStatusFailed, ops[0].Status)
	require.Contains(t, ops[0].FailureReason, reason)
}

// The new service can be scaled at once, without waiting for the old one's
// operation to notice.
func TestScaling_AReplacedServiceDoesNotBlockTheNewOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		for _, id := range []string{"old", "new"} {
			_ = st.Delete(ctx, types.ResourceTypeService, "default", "web")
			svc := &types.Service{ID: id, Name: "web", Namespace: "default"}
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", svc))
			require.NoError(t, c.CreateScalingOperation(ctx, svc, types.ScalingOperationParams{
				TargetScale: 3, StepSize: 1, IntervalSeconds: 5, IsGradual: true}))
			time.Sleep(time.Second)
		}
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
		require.True(t, noScalingOpsInProgress(t, st, "default"))
	})
}

// An operation stored before the ID was recorded still resumes, and a later
// request still stops it.
func TestScaling_ResumesAnOperationWithoutAServiceID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web",
			&types.Service{ID: "web-id", Name: "web", Namespace: "default"}))
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "op", &types.ScalingOperation{
			ID: "op", Namespace: "default", ServiceName: "web", TargetScale: 10, StepSize: 1, Interval: 5,
			StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeGradual}))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		time.Sleep(12 * time.Second)
		require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))
		require.NoError(t, c.CreateScalingOperation(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default"},
			types.ScalingOperationParams{TargetScale: 0, StepSize: 1, IntervalSeconds: 5, IsGradual: true}))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 0, scalingTestScale(t, st, "default", "web"))
		require.True(t, noScalingOpsInProgress(t, st, "default"))
	})
}

// A second gradual request replaces the running one, and the first does not
// come back after a restart.
func TestScaling_ALaterGradualRequestReplacesARunningOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		svc := &types.Service{ID: "web-id", Name: "web", Namespace: "default"}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", svc))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		for _, target := range []int{5, 0} {
			require.NoError(t, c.CreateScalingOperation(ctx, svc, types.ScalingOperationParams{
				TargetScale: target, StepSize: 1, IntervalSeconds: 5, IsGradual: true}))
			time.Sleep(time.Second)
		}
		time.Sleep(time.Minute)
		c.Stop()
		c = NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 0, scalingTestScale(t, st, "default", "web"))
		requireCancelled(t, st, 5, "superseded by a later request to scale to 0")
	})
}

// afterGet runs then once, right after the service is read.
type afterGet struct {
	*store.TestStore
	then atomic.Pointer[func()]
}

func (s *afterGet) Get(ctx context.Context, rt types.ResourceType, ns, name string, out interface{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.TestStore.Get(ctx, rt, ns, name, out)
	if rt == types.ResourceTypeService {
		if then := s.then.Swap(nil); then != nil {
			(*then)()
			return errors.Join(err, ctx.Err())
		}
	}
	return err
}

func TestScaling_AServiceReplacedMidStepIsLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &afterGet{TestStore: store.NewTestStore()}
		old := &types.Service{ID: "old", Name: "web", Namespace: "default"}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", old))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		synctest.Wait()
		replace := func() {
			require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "web"))
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web",
				&types.Service{ID: "new", Name: "web", Namespace: "default"}))
		}
		st.then.Store(&replace)
		require.NoError(t, c.CreateScalingOperation(ctx, old, types.ScalingOperationParams{
			TargetScale: 5, StepSize: 1, IntervalSeconds: 5, IsGradual: true}))
		time.Sleep(time.Minute)
		c.Stop()
		require.Equal(t, 0, scalingTestScale(t, st.TestStore, "default", "web"))
		require.True(t, noScalingOpsInProgress(t, st.TestStore, "default"))
	})
}

// Stopping the server interrupts a resumed operation, even mid-step, without
// failing it.
func TestScaling_AShutdownLeavesTheOperationToResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &afterGet{TestStore: store.NewTestStore()}
		require.NoError(t, st.Create(context.Background(), types.ResourceTypeService, "default", "web",
			&types.Service{ID: "web-id", Name: "web", Namespace: "default"}))
		require.NoError(t, st.Create(context.Background(), types.ResourceTypeScalingOperation, "default", "op", &types.ScalingOperation{
			ID: "op", Namespace: "default", ServiceName: "web", ServiceID: "web-id", TargetScale: 9, StepSize: 1, Interval: 5,
			StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeGradual}))

		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(context.Background()))
		time.Sleep(6 * time.Second)
		c.Stop()
		require.Equal(t, 2, scalingTestScale(t, st.TestStore, "default", "web"))

		ctx, cancel := context.WithCancel(context.Background())
		c = NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		time.Sleep(time.Second)
		stop := func() { cancel() }
		st.then.Store(&stop) // the next step, 4s from now, is cut short
		time.Sleep(time.Minute)
		c.Stop()
		require.False(t, noScalingOpsInProgress(t, st.TestStore, "default"))
	})
}

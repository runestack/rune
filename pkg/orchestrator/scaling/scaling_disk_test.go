package scaling

import (
	"context"
	"sync/atomic"
	"testing"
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

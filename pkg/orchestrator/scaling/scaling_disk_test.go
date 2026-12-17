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

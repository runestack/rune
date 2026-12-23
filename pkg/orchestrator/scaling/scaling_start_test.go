package scaling

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// A gradual stop that runed resumes after a restart remembers the scale it
// was asked at, not the one its last step began from. One stored before that
// was recorded remembers what it did before.
func TestScaling_AResumedStopRemembersWhereItBegan(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded bool
		want     int
	}{
		"recorded":      {true, 5},
		"stored before": {false, 4},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				st, c := startScaling(t, 5)
				scaleTo(t, c, 5, 0, true)
				time.Sleep(7 * time.Second) // steps to 4, then to 3
				c.Stop()
				require.Equal(t, 3, scalingTestScale(t, st, "default", "web"))

				var ops []types.ScalingOperation
				require.NoError(t, st.List(ctx, types.ResourceTypeScalingOperation, "default", &ops))
				require.Len(t, ops, 1)
				op := ops[0]
				require.Equal(t, 4, op.CurrentScale)
				if !tc.recorded {
					op.StartScale = 0
					require.NoError(t, st.Update(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
				}

				c = NewController(st, log.NewTestLogger())
				require.NoError(t, c.Start(ctx))
				time.Sleep(time.Minute)
				c.Stop()
				var svc types.Service
				require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &svc))
				require.Equal(t, 0, svc.Scale)
				require.Equal(t, tc.want, svc.Metadata.LastNonZeroScale)
			})
		})
	}
}

// A stop asked for while an earlier request was still being applied
// remembers the scale it found, not the one the request read.
func TestScaling_AStopRemembersTheScaleItFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startScaling(t, 2) // an earlier 5 → 2 has landed
		scaleTo(t, c, 5, 0, true)   // the request read 5 before it did
		time.Sleep(time.Minute)
		c.Stop()
		var svc types.Service
		require.NoError(t, st.Get(context.Background(), types.ResourceTypeService, "default", "web", &svc))
		require.Equal(t, 0, svc.Scale)
		require.Equal(t, 2, svc.Metadata.LastNonZeroScale)
	})
}

// A crash after the start scale was recorded, before the first step, resumes
// the stop rather than taking the service's scale for another request's.
func TestScaling_AStopRecordedBeforeItsFirstStepResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(2)))
		crashed := NewController(st, log.NewTestLogger()).(*scalingController)
		scaleTo(t, crashed, 5, 0, true) // the request read 5; an earlier 5 → 2 has landed
		var ops []types.ScalingOperation
		require.NoError(t, st.List(ctx, types.ResourceTypeScalingOperation, "default", &ops))
		require.Len(t, ops, 1)
		require.NoError(t, crashed.recordStartScale(ctx, &ops[0], 2))

		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		time.Sleep(time.Minute)
		c.Stop()
		var svc types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &svc))
		require.Equal(t, 0, svc.Scale)
		require.Equal(t, 2, svc.Metadata.LastNonZeroScale)
	})
}

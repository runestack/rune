package scaling

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `rune stop` returns before a reconcile has seen the service at 0, so scaling
// it up again must itself end the pause of a slot that kept failing. Scaling a
// running service up leaves it.
func TestScaling_UpFromZeroEndsAPause(t *testing.T) {
	for _, from := range []int{0, 1} {
		for _, gradual := range []bool{false, true} {
			t.Run(fmt.Sprintf("from=%d/gradual=%v", from, gradual), func(t *testing.T) {
				upFromAPause(t, from, gradual)
			})
		}
	}
}

func upFromAPause(t *testing.T, from int, gradual bool) {
	st := store.NewTestStore()
	defer st.Close()
	ctx := context.Background()
	svc := &types.Service{ID: "svc-p", Name: "p", Namespace: "default", Scale: from,
		Metadata: &types.ServiceMetadata{Generation: 2, TemplateGeneration: 1, LastNonZeroScale: 1}}
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "p", svc))
	ended := time.Now().Add(-time.Second)
	kept := &types.Instance{ID: "k", Name: "p-0", Namespace: "default", ServiceID: "svc-p",
		Status: types.InstanceStatusFailed, FailedAt: &ended, CreatedAt: ended.Add(-time.Minute),
		FailureReason: string(instancectl.RestartReasonFailure), StatusReason: types.ServiceReasonRestartBackoff,
		Metadata: &types.InstanceMetadata{ServiceGeneration: 1, RestartStreak: 3}}
	require.NoError(t, st.Create(ctx, types.ResourceTypeInstance, "default", "k", kept))
	require.False(t, instancectl.RestartAt(svc, kept).IsZero(), "paused to begin with")

	c := NewController(st, log.NewTestLogger())
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	require.NoError(t, c.Start(runCtx))
	defer c.Stop()
	require.NoError(t, c.CreateScalingOperation(ctx, svc, types.ScalingOperationParams{
		CurrentScale: from, TargetScale: 2, StepSize: 1, IntervalSeconds: 1, IsGradual: gradual}))
	require.Eventually(t, func() bool { return scalingTestScale(t, st, "default", "p") > from }, 5*time.Second, 20*time.Millisecond)

	var now types.Instance
	require.NoError(t, st.Get(ctx, types.ResourceTypeInstance, "default", "k", &now))
	assert.Equal(t, from == 0, instancectl.RestartAt(svc, &now).IsZero(), "paused")
}

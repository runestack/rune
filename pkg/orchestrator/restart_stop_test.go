package orchestrator

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/scaling"
	"github.com/runestack/rune/pkg/orchestrator/service"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// restartStub is a service controller whose restart leaves the scale alone,
// as the real one does for a running service.
type restartStub struct{ service.Controller }

func (restartStub) RestartService(context.Context, string, string) (int64, int, error) {
	return 1, 1, nil
}

// `rune stop` then `rune restart`, before the stop is applied, ends running.
func TestRestartService_CancelsAPendingStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web",
			&types.Service{ID: "web-id", Name: "web", Namespace: "default", Scale: 1, Metadata: &types.ServiceMetadata{}}))
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "stop", &types.ScalingOperation{
			ID: "stop", Namespace: "default", ServiceName: "web", ServiceID: "web-id", CurrentScale: 1, TargetScale: 0,
			StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))
		scaler := scaling.NewController(st, log.NewTestLogger())
		o := &orchestrator{store: st, serviceController: restartStub{}, scalingController: scaler}

		_, _, err := o.RestartService(ctx, "default", "web")
		require.NoError(t, err)
		require.NoError(t, scaler.Start(ctx)) // the stop is still there to recover
		time.Sleep(time.Minute)
		scaler.Stop()

		var svc types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &svc))
		require.Equal(t, 1, svc.Scale)
	})
}

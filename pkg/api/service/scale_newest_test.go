package service

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

// A request for the scale the service has still creates an operation, so it
// supersedes an earlier one still on its way elsewhere.
func TestScaleService_AtTheTargetStillCreatesAnOperation(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default", Scale: 3}))
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())

	resp, err := svc.ScaleService(ctx, &generated.ScaleServiceRequest{Name: "web", Namespace: "default", Scale: 3})
	require.NoError(t, err)
	require.Equal(t, "Service already at scale 3", resp.Status.Message)
	require.NotEmpty(t, resp.ScalingOperationId)
	op, err := fake.GetScalingOperation(ctx, "default", resp.ScalingOperationId)
	require.NoError(t, err)
	require.Equal(t, 3, op.TargetScale)
}

func TestScaleRequestEnded(t *testing.T) {
	web := func(scale int) *types.Service { return &types.Service{Name: "web", Scale: scale} }
	op := func(status types.ScalingOperationStatus, reason string) *types.ScalingOperation {
		return &types.ScalingOperation{TargetScale: 0, Status: status, FailureReason: reason}
	}
	for name, tc := range map[string]struct {
		op      *types.ScalingOperation
		service *types.Service
		want    string
	}{
		"no operation": {nil, web(1), ""},
		"in progress":  {op(types.ScalingOperationStatusInProgress, ""), web(1), ""},
		"completed":    {op(types.ScalingOperationStatusCompleted, ""), web(0), ""},
		"superseded": {op(types.ScalingOperationStatusCancelled, "superseded by a restart"), web(1),
			"scaling web to 0 stopped: superseded by a restart"},
		"failed": {op(types.ScalingOperationStatusFailed, "service default/web is being deleted"), web(0),
			"scaling web to 0 failed: service default/web is being deleted"},
		"scaled again after it completed": {op(types.ScalingOperationStatusCompleted, ""), web(2),
			"scaling web to 0 stopped: the scale was changed to 2 by another request"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, scaleRequestEnded(tc.op, tc.service))
		})
	}
}

// A waiting `rune scale` or `rune stop` hears that its request was superseded
// instead of waiting out its timeout.
func TestWatchScaling_EndsWhenTheRequestIsSuperseded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		fake := orchestrator.NewFakeOrchestrator()
		require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default", Scale: 1}))
		fake.SetScalingOperation(&types.ScalingOperation{ID: "stop", Namespace: "default", ServiceName: "web",
			TargetScale: 0, Status: types.ScalingOperationStatusCancelled, FailureReason: "superseded by a restart"})
		svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())

		stream := &scalingStream{ctx: ctx}
		require.NoError(t, svc.WatchScaling(&generated.WatchScalingRequest{
			ServiceName: "web", Namespace: "default", TargetScale: 0, OperationId: "stop"}, stream))
		require.Len(t, stream.sent, 1)
		require.Equal(t, int32(codes.Aborted), stream.sent[0].Status.Code)
		require.Equal(t, "scaling web to 0 stopped: superseded by a restart", stream.sent[0].Status.Message)
	})
}

type scalingStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent []*generated.ScalingStatusResponse
}

func (s *scalingStream) Context() context.Context { return s.ctx }
func (s *scalingStream) Send(r *generated.ScalingStatusResponse) error {
	s.sent = append(s.sent, r)
	return nil
}

// Superseded by a request for the same scale, the request is carried on by it.
func TestWatchScaling_FollowsASupersedingRequestForTheSameScale(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	set := func(id string, target int, status types.ScalingOperationStatus, by string) {
		fake.SetScalingOperation(&types.ScalingOperation{ID: id, Namespace: "default", ServiceName: "web",
			TargetScale: target, Status: status, SupersededBy: by, FailureReason: "superseded"})
	}
	set("a", 5, types.ScalingOperationStatusCancelled, "b")
	set("b", 5, types.ScalingOperationStatusCancelled, "c")
	set("c", 5, types.ScalingOperationStatusInProgress, "")
	require.Equal(t, "c", svc.followScaleRequest(ctx, "default", "a").ID)

	set("c", 2, types.ScalingOperationStatusInProgress, "")
	require.Equal(t, "b", svc.followScaleRequest(ctx, "default", "a").ID, "stops at a request for another scale")
	require.Nil(t, svc.followScaleRequest(ctx, "default", "missing"))
}

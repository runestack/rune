package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCast_RefusesAPlanThatChanged(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())

	cast := func(expected *generated.Plan) (*generated.CastResponse, error) {
		req := webCastRequest(t, false)
		req.Spec.ExpectedPlan = expected
		return s.Cast(ctx, req)
	}
	shown, err := s.Plan(ctx, &generated.PlanRequest{Spec: webCastRequest(t, false).Spec})
	require.NoError(t, err)
	require.Zero(t, shown.Plan.Revision)

	_, err = cast(shown.Plan)
	require.NoError(t, err)
	_, err = cast(shown.Plan)
	require.Equal(t, codes.Aborted, status.Code(err), "%v", err)

	resp, err := cast(nil)
	require.NoError(t, err)
	require.EqualValues(t, 2, resp.Release.Revision, "the refused cast must not take a revision")

	// Cast again within a second or so, as right after the prompt.
	again, err := s.Plan(ctx, &generated.PlanRequest{Spec: webCastRequest(t, false).Spec})
	require.NoError(t, err)
	_, err = cast(again.Plan)
	require.NoError(t, err)
	again.Plan.CreatedAt = ""
	_, err = cast(again.Plan)
	require.Equal(t, codes.Aborted, status.Code(err), "%v", err)
}

func TestProtoToExpectedPlan_KeepsEveryAction(t *testing.T) {
	for n, name := range generated.Action_name {
		if n == 0 {
			continue
		}
		got := protoToExpectedPlan(&generated.Plan{Changes: []*generated.PlannedChange{
			{Ref: &generated.OwnerRef{Name: "web"}, Action: generated.Action(n), Owner: "prod/other"},
		}})
		require.Equal(t, "prod/other", got.Changes[0].Owner)
		require.Equal(t, generated.Action(n), toProtoAction(got.Changes[0].Action), name)
	}
}

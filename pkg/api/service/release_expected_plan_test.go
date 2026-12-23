package service

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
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

// A cast that takes kept volumes into use compares them with the plan shown too.
func TestCast_KeptVolumesAreInThePlan(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	ctl := releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger())
	s := NewReleaseService(ctl, st, log.NewTestLogger())
	vol := &types.Volume{Name: "data-db-0", Namespace: "default", StorageClassName: "local", ReclaimPolicy: types.ReclaimPolicyDelete}
	vol.Keep(time.Now())
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
	spec := webCastRequest(t, false).Spec
	web := spec.Resources[0]
	ref := &generated.OwnerRef{ResourceType: "volume", Namespace: "default", Name: "data-db-0"}

	spec.Mounts = []*generated.ServiceMounts{{Service: web, Volumes: []*generated.OwnerRef{ref}}}
	shown, err := s.Plan(ctx, &generated.PlanRequest{Spec: spec})
	require.NoError(t, err)
	require.Empty(t, shown.Plan.Changes[0].EndsKeep, "a claim doesn't take it over")
	spec.Mounts = []*generated.ServiceMounts{{Service: web, Made: []*generated.OwnerRef{ref}}}
	shown, err = s.Plan(ctx, &generated.PlanRequest{Spec: spec})
	require.NoError(t, err)
	require.Len(t, shown.Plan.Changes[0].EndsKeep, 1)
	require.True(t, proto.Equal(ref, shown.Plan.Changes[0].EndsKeep[0]))
	require.Equal(t, []types.OwnerRef{protoToOwnerRef(ref)}, protoToExpectedPlan(shown.Plan).Changes[0].EndsKeep)
}

func TestGetRelease_Strays(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	_, err := s.Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)
	require.NoError(t, st.Create(ctx, types.ResourceTypeConfigmap, "default", "old",
		&types.Configmap{Name: "old", Namespace: "default", OwnedBy: &types.OwnedBy{Release: "app", Namespace: "default"}}))
	for _, ask := range []bool{false, true} {
		got, err := s.GetRelease(ctx, &generated.GetReleaseRequest{Namespace: "default", Name: "app", Strays: ask})
		require.NoError(t, err)
		if !ask {
			require.Empty(t, got.Strays)
			continue
		}
		require.Len(t, got.Strays, 1)
		require.Equal(t, "old", got.Strays[0].Name)
	}
}

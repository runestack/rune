package service

import (
	"context"
	"encoding/json"
	"strings"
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

func TestCast_RefusesToMove(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	in := func(namespace string) *generated.CastRequest {
		raw, err := json.Marshal(&types.Service{Name: "web", Namespace: namespace, Image: "nginx:1"})
		require.NoError(t, err)
		return &generated.CastRequest{Spec: &generated.ReleaseSpec{
			Name: "app", Namespace: "default",
			Resources: []*generated.OwnerRef{{ResourceType: "service", Namespace: namespace, Name: "web"}},
			Payloads:  &generated.RenderedPayloads{Services: map[string]string{"service/" + namespace + "/web": string(raw)}},
		}}
	}
	_, err := s.Cast(ctx, in("prod"))
	require.NoError(t, err)

	_, err = s.Cast(ctx, in("default"))
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	require.True(t, strings.HasPrefix(status.Convert(err).Message(), "this would move resources"), "%v", err)

	req := in("default")
	req.Spec.Move = true
	_, err = s.Cast(ctx, req)
	require.NoError(t, err)

	req.Spec.FileNamespaces = true
	spec, err := protoToSpec(req.Spec)
	require.NoError(t, err)
	require.True(t, spec.Move && spec.FileNamespaces)
	spec, err = protoToSpec(in("default").Spec)
	require.NoError(t, err)
	require.False(t, spec.Move || spec.FileNamespaces)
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

	// A client that sends no plan has to agree in another way.
	raw, err := json.Marshal(&types.Service{Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1, Volumes: []types.VolumeMount{
		{Name: "data", MountPath: "/d", ClaimTemplate: &types.VolumeClaimTemplate{StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO}}}})
	require.NoError(t, err)
	made := *vol
	made.Name = "data-web-0"
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, made.Namespace, made.Name, &made))
	req := webCastRequest(t, false)
	req.Spec.Payloads.Services["service/default/web"] = string(raw)
	_, err = s.Cast(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	require.Regexp(t, "^this cast would use volumes that are kept on purpose, and end that: default/data-web-0. Nothing was applied", status.Convert(err).Message())
	req.Spec.EndKeep = true
	_, err = s.Cast(ctx, req)
	require.NoError(t, err)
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
	pending := toProtoRelease(&types.Release{Name: "app", PendingPrune: []types.OwnerRef{{Name: "old"}}}).PendingPrune
	require.Len(t, pending, 1)
	require.Equal(t, "old", pending[0].Name)
}

// Clients compare it with what GetService says.
func TestPlan_SaysWhichVersionItReplaces(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	orch := orchestrator.NewFakeOrchestrator()
	s := NewReleaseService(releasectl.NewController(orch, st, log.NewTestLogger()), st, log.NewTestLogger())
	req := &generated.PlanRequest{Spec: webCastRequest(t, false).Spec}
	req.Spec.Resources = append(req.Spec.Resources, &generated.OwnerRef{ResourceType: "configmap", Namespace: "default", Name: "cfg"})

	resp, err := s.Plan(ctx, req)
	require.NoError(t, err)
	require.Len(t, resp.Plan.Changes, 2)
	require.NotNil(t, resp.Plan.Changes[0].Replaces, "a new service")
	require.True(t, proto.Equal(&generated.ServiceVersion{}, resp.Plan.Changes[0].Replaces))
	require.Nil(t, resp.Plan.Changes[1].Replaces)

	web := &types.Service{ID: "w", Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1, Metadata: &types.ServiceMetadata{
		Generation: 9, TemplateGeneration: 7, UpdatedAt: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)}}
	require.NoError(t, orch.CreateService(ctx, web))
	resp, err = s.Plan(ctx, req)
	require.NoError(t, err)
	meta := (&ServiceService{}).toProto(web).Metadata
	require.True(t, proto.Equal(&generated.ServiceVersion{TemplateGeneration: 7, UpdatedAt: meta.UpdatedAt}, resp.Plan.Changes[0].Replaces),
		"got %v", resp.Plan.Changes[0].Replaces)
}

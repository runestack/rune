package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDeleteRelease_KeepVolumes(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	_, err := s.Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-web-0",
		&types.Volume{Name: "data-web-0", Namespace: "default", OwnerService: "default/web", Size: "10Gi", ReclaimPolicy: types.ReclaimPolicyDelete}))
	got, err := s.GetRelease(ctx, &generated.GetReleaseRequest{Namespace: "default", Name: "app"})
	require.NoError(t, err)
	require.True(t, got.CanKeepVolumes)

	resp, err := s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app", KeepVolumes: true})
	require.NoError(t, err)
	var v types.Volume
	require.NoError(t, st.Get(ctx, types.ResourceTypeVolume, "default", "data-web-0", &v))
	require.Len(t, resp.KeptVolumes, 1)
	require.Equal(t, "default/data-web-0", resp.KeptVolumes[0].Namespace+"/"+resp.KeptVolumes[0].Name)
	require.Equal(t, v.Kept.Since.Format("2006-01-02T15:04:05Z07:00"), resp.KeptVolumes[0].Since)
	require.Equal(t, "10Gi", resp.KeptVolumes[0].Size)

	// The CLI prints the message of this code as it is.
	_, err = s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app", KeepVolumes: true})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Regexp(t, "^this command deleted nothing: release default/app is deleted already", status.Convert(err).Message())
}

// The CLI prints the message of this code as it is, too.
func TestDeleteRelease_RefusesIfAnotherServiceNeedsAVolume(t *testing.T) {
	ctx := context.Background()
	st, orch := store.NewTestStore(), orchestrator.NewFakeOrchestrator()
	s := NewReleaseService(releasectl.NewController(orch, st, log.NewTestLogger()), st, log.NewTestLogger())
	_, err := s.Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-web-0",
		&types.Volume{Name: "data-web-0", Namespace: "default", OwnerService: "default/web", ReclaimPolicy: types.ReclaimPolicyDelete}))
	require.NoError(t, orch.CreateService(ctx, &types.Service{Name: "report", Namespace: "default",
		Volumes: []types.VolumeMount{{Name: "data", Claim: &types.VolumeClaim{Name: "data-web-0"}}}}))
	_, err = s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, "other services need volumes of this release, so nothing was deleted: service default/report needs volume default/data-web-0. "+
		"Delete the release with --keep-volumes, or delete what needs them first", status.Convert(err).Message())
}

func TestPlan_NamesKeptVolumesOfTheMounts(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	v := &types.Volume{Name: "data-web-0", Namespace: "default", Kept: &types.VolumeKept{}}
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", v.Name, v))
	web := &generated.OwnerRef{ResourceType: "service", Namespace: "default", Name: "web"}
	resp, err := s.Plan(ctx, &generated.PlanRequest{Spec: &generated.ReleaseSpec{Name: "app", Namespace: "default", Resources: []*generated.OwnerRef{web},
		Mounts: []*generated.ServiceMounts{{Service: web, Volumes: []*generated.OwnerRef{{ResourceType: "volume", Namespace: "default", Name: v.Name}}}}}})
	require.NoError(t, err)
	require.Len(t, resp.Plan.Changes[0].Notes, 1)
	require.Contains(t, resp.Plan.Changes[0].Notes[0], "default/data-web-0")
}

// Plan needs both to say that the cast would delete a volume it needs.
func TestProtoToSpec_Uses(t *testing.T) {
	svc := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: "default", Name: "web"}
	shared := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "shared"}
	spec, err := protoToSpec(&generated.ReleaseSpec{Name: "app", Mounts: []*generated.ServiceMounts{{Service: toProtoOwnerRef(svc),
		Volumes: []*generated.OwnerRef{toProtoOwnerRef(shared)}, Templates: map[string]string{"data": "delete"}}}})
	require.NoError(t, err)
	require.Equal(t, map[string]release.Uses{svc.Key(): {Volumes: []types.OwnerRef{shared},
		Templates: map[string]types.ReclaimPolicy{"data": types.ReclaimPolicyDelete}}}, spec.Options.Uses)
	require.Equal(t, release.Mounted{Claimed: []types.OwnerRef{shared}}, spec.Mounts[svc.Key()])
}

package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lateOrch struct{ *orchestrator.FakeOrchestrator }

func (o lateOrch) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	resp, err := o.FakeOrchestrator.DeleteService(ctx, req)
	if resp != nil {
		resp.VolumesAtRisk = req.KeepVolumes
	}
	return resp, err
}

func TestDeleteRelease_KeepVolumes(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(lateOrch{orchestrator.NewFakeOrchestrator()}, st, log.NewTestLogger()), st, log.NewTestLogger())
	_, err := s.Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)
	for name, policy := range map[string]types.ReclaimPolicy{"data-web-0": types.ReclaimPolicyDelete, "data-web-1": ""} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", name,
			&types.Volume{Name: name, Namespace: "default", OwnerService: "default/web", ReclaimPolicy: policy}))
	}

	got, err := s.GetRelease(ctx, &generated.GetReleaseRequest{Namespace: "default", Name: "app"})
	require.NoError(t, err)
	require.NotNil(t, got.Release.KeepVolumes, "this tells the CLI that all volumes can be kept")
	assert.False(t, *got.Release.KeepVolumes)

	out, err := s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app", KeepVolumes: true})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"default/data-web-0 delete", "default/data-web-1"}, out.Details)
	assert.Equal(t, "already being deleted before, so their volumes may be gone: default/web", out.Message)
}

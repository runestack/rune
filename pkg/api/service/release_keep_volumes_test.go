package service

import (
	"context"
	"errors"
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

func TestDeleteRelease_KeepVolumes(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	_, err := s.Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)
	for name, policy := range map[string]types.ReclaimPolicy{"data-web-0": types.ReclaimPolicyDelete, "data-web-1": ""} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", name,
			&types.Volume{Name: name, Namespace: "default", OwnerService: "default/web", ReclaimPolicy: policy}))
	}
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-web-2",
		&types.Volume{Name: "data-web-2", Namespace: "default", OwnerService: "default/web", Status: types.VolumeStatusFailed}))

	got, err := s.GetRelease(ctx, &generated.GetReleaseRequest{Namespace: "default", Name: "app"})
	require.NoError(t, err)
	require.NotNil(t, got.Release.KeepVolumes, "this tells the CLI that all volumes can be kept")
	assert.False(t, *got.Release.KeepVolumes)

	out, err := s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app", KeepVolumes: true})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"default/data-web-0 delete", "default/data-web-1"}, out.Details)
	assert.Contains(t, out.Message, "hold no data: default/data-web-2.")
}

func TestKeptVolumesWarning(t *testing.T) {
	ref := func(name string) types.OwnerRef { return types.OwnerRef{Namespace: "default", Name: name} }
	assert.Empty(t, keptVolumesWarning(releasectl.KeptVolumes{Volumes: []*types.Volume{{Name: "a", Status: types.VolumeStatusPending}, {Name: "b", Handle: "/b", Status: types.VolumeStatusFailed}}}))
	assert.Equal(t, "These services were gone or being deleted before, so any volumes they had made from a claimTemplate may be gone too: default/db, default/web. "+
		"'rune volume list' shows what is left once the services are gone. These volumes were already gone: default/a, default/b.",
		keptVolumesWarning(releasectl.KeptVolumes{AtRisk: []types.OwnerRef{ref("db"), ref("web")}, Missing: []types.OwnerRef{ref("a"), ref("b")}}))
	assert.Contains(t, keptVolumesWarning(releasectl.KeptVolumes{TooLate: true}), "already been deleted, and not by a delete that is known to have kept")
	assert.Equal(t, "The volumes in these namespaces could not be listed, so check them with 'rune volume list': a, b. Creating the storage of these volumes had failed, so they hold no data: default/c, default/d. "+
		"Delete them with 'rune volume delete' before casting the release again, or it fails on them.",
		keptVolumesWarning(releasectl.KeptVolumes{Unknown: []string{"a", "b"}, Volumes: []*types.Volume{
			{Namespace: "default", Name: "c", Status: types.VolumeStatusFailed}, {Namespace: "default", Name: "d", Status: types.VolumeStatusStalled}}}))
}

type unlistable struct{ store.Store }

func (unlistable) List(ctx context.Context, rt types.ResourceType, ns string, out interface{}) error {
	return errors.New("disk error")
}

// A script must not take this for a success, and the delete must not be lost.
func TestDeleteRelease_KeepVolumesCannotList(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	orch := orchestrator.NewFakeOrchestrator()
	_, err := NewReleaseService(releasectl.NewController(orch, st, log.NewTestLogger()), st, log.NewTestLogger()).Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)

	s := NewReleaseService(releasectl.NewController(orch, unlistable{st}, log.NewTestLogger()), st, log.NewTestLogger())
	_, err = s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app", KeepVolumes: true})
	require.ErrorContains(t, err, "the release was deleted, but")
	require.ErrorContains(t, err, "'rune volume list': default.")
	got, err := s.GetRelease(ctx, &generated.GetReleaseRequest{Namespace: "default", Name: "app"})
	require.NoError(t, err)
	assert.Equal(t, string(types.ReleaseStatusUninstalled), got.Release.Status)
}

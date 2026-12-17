package releasectl

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

type unlistable struct{ store.Store }

func (unlistable) List(context.Context, types.ResourceType, string, interface{}) error {
	return errors.New("disk error")
}

func TestUninstall_KeepVolumesRefusesToDestroyData(t *testing.T) {
	ctx := context.Background()
	c, st := newTestController(t)
	web := svcRef("default", "web")
	_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: web}}},
		Payloads{Services: map[string]*types.Service{web.Key(): validPayload()}})
	require.NoError(t, err)
	vol := &types.Volume{Name: "data-web-0", Namespace: "default", OwnerService: "default/web", ReclaimPolicy: types.ReclaimPolicyDelete}
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	untouched := func() {
		t.Helper()
		rel, err := c.releases.GetByName(ctx, "default", "app")
		require.NoError(t, err)
		require.Equal(t, types.ReleaseStatusDeployed, rel.Status)
		_, err = c.orch.GetService(ctx, "default", "web")
		require.NoError(t, err)
	}

	require.ErrorIs(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true}), types.ErrVolumesNotKept)
	untouched()

	listed := c.volumes
	c.volumes = repos.NewVolumeRepo(unlistable{st})
	require.ErrorContains(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true}), "this command deleted nothing")
	untouched()
	c.volumes = listed

	vol.OwnerService = "" // what rune volume detach does
	require.NoError(t, st.Update(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true}))
}

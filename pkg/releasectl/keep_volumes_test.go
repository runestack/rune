package releasectl

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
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

	require.ErrorContains(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true}), "deleted already")
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true, Purge: true}))
	_, err = c.releases.GetByName(ctx, "default", "app")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// The volumes to look at are in the namespaces of the services, and whoever may
// not delete those learns nothing about them.
func TestUninstall_KeepVolumesChecksEveryNamespace(t *testing.T) {
	ctx := context.Background()
	for _, ns := range []string{"default", "other"} {
		c, st := newTestController(t)
		api, web := svcRef("default", "api"), svcRef("other", "web")
		first, other := validPayload(), validPayload()
		first.Name, other.Namespace = "api", "other"
		_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: api}, {Ref: web}}},
			Payloads{Services: map[string]*types.Service{api.Key(): first, web.Key(): other}})
		require.NoError(t, err)
		for _, in := range []string{"default", "other"} { // the test store can't list an empty namespace
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, in, "free", &types.Volume{Name: "free", Namespace: in}))
		}
		owner := map[string]string{"default": "default/api", "other": "other/web"}[ns]
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, ns, "data-0",
			&types.Volume{Name: "data-0", Namespace: ns, OwnerService: owner, ReclaimPolicy: types.ReclaimPolicyDelete}))

		err = c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true})
		require.ErrorIs(t, err, types.ErrVolumesNotKept)
		require.ErrorContains(t, err, "data-0 -n "+ns)

		c.SetAdmission(authz.NewGate(castScoped{}))
		err = c.Uninstall(authctx.WithSubject(ctx, "ci"), "default", "app", UninstallOptions{KeepVolumes: true})
		require.True(t, authz.IsDenied(err), "got %v", err)
		require.NotContains(t, err.Error(), "data-0")
	}
}

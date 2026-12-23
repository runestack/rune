package service

import (
	"testing"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteService_KeepVolumes(t *testing.T) {
	for _, keep := range []bool{false, true} {
		ctx, st, _, _, controller := setupTestServiceController(t)
		svc := createTestService(ctx, t, st, "db")
		svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/d", ClaimTemplate: &types.VolumeClaimTemplate{Size: "1Gi"}}}
		require.NoError(t, st.Update(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, svc))
		for _, name := range []string{"data-db-0", "data-db-1", "declared"} {
			vol := &types.Volume{Name: name, Namespace: svc.Namespace, OwnerService: svc.Namespace + "/db", Handle: "/v",
				ReclaimPolicy: types.ReclaimPolicyDelete, BoundNode: "n", BoundClaim: svc.Namespace + "/db-0", Status: types.VolumeStatusBound}
			if name == "declared" { // by a release since, so the service has no say in it
				vol.OwnedBy = &types.OwnedBy{Release: "app", Namespace: svc.Namespace}
			}
			if name != "data-db-0" {
				vol.Keep(time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC))
			}
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
		}

		step := types.FinalizerTypeVolumeCleanup
		if keep {
			step = types.FinalizerTypeVolumeRelease
		}
		for _, dry := range []bool{true, false} {
			resp, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: svc.Namespace, Name: svc.Name, KeepVolumes: keep, DryRun: dry})
			require.NoError(t, err)
			var steps []types.FinalizerType
			for _, f := range resp.Finalizers {
				steps = append(steps, f.Type)
			}
			assert.Equal(t, []types.FinalizerType{types.FinalizerTypeInstanceCleanup, step, types.FinalizerTypeServiceDeregister}, steps)
			require.Len(t, resp.Warnings, 1)
			assert.Contains(t, resp.Warnings[0], "these volumes stay: data-db-1 (kept on purpose since 2026-01-02 03:04 UTC). ")
		}
		var got types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &got))
		assert.Equal(t, []types.FinalizerType{types.FinalizerTypeInstanceCleanup, step}, got.Metadata.Finalizers)

		require.NoError(t, controller.Start(ctx))
		require.Eventually(t, func() bool {
			return store.IsNotFoundError(st.Get(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &got))
		}, 10*time.Second, 20*time.Millisecond)
		_ = controller.Stop()
		err := st.Get(ctx, types.ResourceTypeVolume, svc.Namespace, "data-db-0", &types.Volume{})
		if keep {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, store.ErrNotFound)
		}
		require.NoError(t, st.Get(ctx, types.ResourceTypeVolume, svc.Namespace, "data-db-1", &types.Volume{}))
	}
}

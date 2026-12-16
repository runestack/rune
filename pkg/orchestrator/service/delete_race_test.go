package service

import (
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A spec that gains a claim template after the delete read the service, but
// before it marked it, still needs its volumes cleaned up.
func TestDeleteService_FinalizersComeFromTheSpecItDeletes(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	st.afterGet = func() {
		var svc types.Service
		require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "svc", &svc, func() error {
			svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}}}
			return nil
		}))
	}
	_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
	require.NoError(t, err)

	var got types.Service
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "svc", &got))
	assert.Equal(t, []types.FinalizerType{types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup},
		got.Metadata.Finalizers)
}

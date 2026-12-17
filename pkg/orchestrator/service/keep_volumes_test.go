package service

import (
	"testing"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fInst = types.FinalizerTypeInstanceCleanup
	fDel  = types.FinalizerTypeVolumeCleanup
	fKeep = types.FinalizerTypeVolumeRelease
)

func finalizersOf(resp *types.DeletionResponse) (out []types.FinalizerType) {
	for _, f := range resp.Finalizers {
		out = append(out, f.Type)
	}
	return out
}

func TestDeleteService_KeepVolumes(t *testing.T) {
	ctx, st, _, _, controller := setupTestServiceController(t)
	svc := createTestService(ctx, t, st, "db")
	svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/d", ClaimTemplate: &types.VolumeClaimTemplate{Size: "1Gi"}}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, svc))
	vol := &types.Volume{Name: "data-db-0", Namespace: svc.Namespace, OwnerService: svc.Namespace + "/db", Handle: "/v",
		ReclaimPolicy: types.ReclaimPolicyDelete, BoundNode: "n", BoundClaim: svc.Namespace + "/db-0", Status: types.VolumeStatusBound}
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
	req := func(keep, dry bool) *types.DeletionRequest {
		return &types.DeletionRequest{Namespace: svc.Namespace, Name: svc.Name, KeepVolumes: keep, DryRun: dry}
	}
	stored := func() []types.FinalizerType {
		var got types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &got))
		return got.Metadata.Finalizers
	}

	dry, err := controller.DeleteService(ctx, req(true, true))
	require.NoError(t, err)
	assert.Equal(t, []types.FinalizerType{fInst, fKeep, types.FinalizerTypeServiceDeregister}, finalizersOf(dry))
	resp, err := controller.DeleteService(ctx, req(true, false))
	require.NoError(t, err)
	assert.Equal(t, []types.FinalizerType{fInst, fKeep, types.FinalizerTypeServiceDeregister}, finalizersOf(resp))
	assert.False(t, resp.VolumesAtRisk)
	assert.Equal(t, []types.FinalizerType{fInst, fKeep}, stored())

	// A later delete that doesn't ask for it changes nothing.
	_, err = controller.DeleteService(ctx, req(false, false))
	require.NoError(t, err)
	assert.Equal(t, []types.FinalizerType{fInst, fKeep}, stored())

	require.NoError(t, controller.Start(ctx))
	defer func() { _ = controller.Stop() }()
	require.Eventually(t, func() bool {
		var got types.Service
		return store.IsNotFoundError(st.Get(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &got))
	}, 10*time.Second, 20*time.Millisecond)
	var left types.Volume
	require.NoError(t, st.Get(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &left))
	assert.Equal(t, svc.Namespace+"/db", left.OwnerService)
	assert.Equal(t, types.ReclaimPolicyDelete, left.ReclaimPolicy)
	assert.Empty(t, left.BoundNode)
}

func TestDeleteService_KeepVolumesOfARunningTeardown(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after []types.FinalizerType
		atRisk        bool
		template      bool
	}{
		"still stopping":                {[]types.FinalizerType{fInst, fDel}, []types.FinalizerType{fInst, fKeep}, false, true},
		"deleting volumes":              {[]types.FinalizerType{fDel}, []types.FinalizerType{fKeep}, true, true},
		"keeps them already":            {[]types.FinalizerType{fInst, fKeep}, []types.FinalizerType{fInst, fKeep}, false, true},
		"volumes deleted":               {nil, nil, true, true},
		"without volumes":               {[]types.FinalizerType{fInst}, []types.FinalizerType{fInst}, false, false},
		"without volumes, nothing left": {nil, nil, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, controller := setupPreconditionTest(t)
			now := time.Now()
			var vols []types.VolumeMount
			if tc.template {
				vols = []types.VolumeMount{{Name: "data", MountPath: "/d", ClaimTemplate: &types.VolumeClaimTemplate{Size: "1Gi"}}}
			}
			set := func(revision int) {
				require.NoError(t, st.TestStore.Update(ctx, types.ResourceTypeService, "default", "svc", &types.Service{
					ID: "svc", Name: "svc", Namespace: "default", Status: types.ServiceStatusDeleted, Volumes: vols,
					Metadata: &types.ServiceMetadata{DeletionTimestamp: &now, Finalizers: append([]types.FinalizerType(nil), tc.before...),
						OwnedBy: &types.OwnedBy{Release: "app", Namespace: "default", Revision: revision}},
				}))
			}
			fins := func() []types.FinalizerType {
				var got types.Service
				require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &got))
				return got.Metadata.Finalizers
			}
			req := &types.DeletionRequest{Namespace: "default", Name: "svc", KeepVolumes: true, Precondition: ownedByRevisionOne}

			set(2)
			_, err := controller.DeleteService(ctx, req)
			require.ErrorIs(t, err, errNotRevisionOne)
			assert.Equal(t, tc.before, fins(), "someone else's teardown stays as it is")

			set(1)
			resp, err := controller.DeleteService(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, tc.after, fins())
			assert.Equal(t, tc.atRisk, resp.VolumesAtRisk)
			assert.True(t, resp.AlreadyDeleting)
		})
	}
}

// Another delete marks the service between this one's read and its write.
func TestDeleteService_KeepVolumesAfterARace(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	now := time.Now()
	st.afterGet = func() {
		require.NoError(t, st.TestStore.Update(ctx, types.ResourceTypeService, "default", "svc", &types.Service{
			ID: "svc", Name: "svc", Namespace: "default", Status: types.ServiceStatusDeleted,
			Metadata: &types.ServiceMetadata{DeletionTimestamp: &now, Finalizers: []types.FinalizerType{fInst, fDel}},
		}))
	}
	_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", KeepVolumes: true})
	require.NoError(t, err)
	var got types.Service
	require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &got))
	assert.Equal(t, []types.FinalizerType{fInst, fKeep}, got.Metadata.Finalizers)
}

// The service is gone and created again between this delete's read and its write.
func TestDeleteService_KeepVolumesOfARecreatedService(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	now := time.Now()
	update := func(md *types.ServiceMetadata) {
		require.NoError(t, st.TestStore.Update(ctx, types.ResourceTypeService, "default", "svc",
			&types.Service{ID: "svc", Name: "svc", Namespace: "default", Metadata: md}))
	}
	for _, md := range []*types.ServiceMetadata{nil, {}} {
		update(&types.ServiceMetadata{DeletionTimestamp: &now, Finalizers: []types.FinalizerType{fInst, fDel}})
		st.afterGet = func() { update(md) }
		_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", KeepVolumes: true})
		require.ErrorContains(t, err, "created again")
	}
}

package releasectl

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func otherOwned(image string) *types.Service {
	s := stateService("THEIRS", image, 1)
	s.Metadata.OwnedBy = &types.OwnedBy{Release: "other", Namespace: "default"}
	return s
}

// The plan saw our service, but by prune time someone else's holds the name.
func TestPrune_LeavesAResourceAnotherOwnerNowHolds(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	require.NoError(t, c.orch.CreateService(ctx, otherOwned("theirs:1")))

	ref := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp}
	require.NoError(t, a.Prune(ctx, ref))
	require.NoError(t, a.Revert(ctx, ref), "nothing was touched, so nothing to revert")

	after, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "theirs:1", after.Image)
	assert.Nil(t, after.Metadata.DeletionTimestamp)
}

func TestUninstall_LeavesWhatAnotherReleaseNowOwns(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	ref := svcRef("default", "web")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}}}
	_, _, err := c.Cast(ctx, spec, Payloads{Services: map[string]*types.Service{
		ref.Key(): {Name: "web", Namespace: "default", Image: "nginx:1"},
	}})
	require.NoError(t, err)

	// Deleted out of band and recreated by another release.
	fake := c.orch.(*orchestrator.FakeOrchestrator)
	_, err = fake.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "web"})
	require.NoError(t, err)
	require.NoError(t, fake.CreateService(ctx, otherOwned("theirs:1")))

	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{}))
	after, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err, "uninstall must not delete another release's service")
	assert.Equal(t, "theirs:1", after.Image)
}

// failingGet makes every service lookup fail with something other than
// not-found.
type failingGet struct{ *orchestrator.FakeOrchestrator }

func (failingGet) GetService(context.Context, string, string) (*types.Service, error) {
	return nil, errors.New("store unavailable")
}

func TestPlan_AFailedLookupIsNotAnAbsentResource(t *testing.T) {
	c, _ := newTestController(t)
	c.orch = failingGet{c.orch.(*orchestrator.FakeOrchestrator)}
	ref := svcRef("default", "web")
	_, err := c.Plan(context.Background(), release.ReleaseSpec{
		Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "store unavailable")
}

// An --atomic rollback of an adopt must put the resource back as it was:
// unmanaged, so a later cast needs --adopt again.
func TestRevert_AnAdoptLeavesTheResourceUnmanaged(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	sec := secretRef("default", "creds")
	cm := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}
	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	require.NoError(t, c.secrets.Create(ctx, &types.Secret{Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}))
	require.NoError(t, c.configs.Create(ctx, cmRef(cm), &types.Configmap{Name: "cfg", Namespace: "default"}))
	require.NoError(t, c.volumes.Create(ctx, &types.Volume{Name: "data", Namespace: "default", StorageClassName: "local", Size: "1Gi"}))

	a := &applier{c: c, stamp: appStamp, p: Payloads{
		Secrets:    map[string]*types.Secret{sec.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v2"}}},
		Configmaps: map[string]*types.Configmap{cm.Key(): {Name: "cfg", Namespace: "default"}},
		Volumes:    map[string]*types.Volume{vol.Key(): {Name: "data", Namespace: "default", StorageClassName: "local", Size: "1Gi"}},
	}}
	for _, ref := range []types.OwnerRef{sec, cm, vol} {
		require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionAdopt}))
		require.NoError(t, a.Revert(ctx, ref))
		state, err := (&liveLookup{c: c}).Lookup(ref)
		require.NoError(t, err)
		assert.Nil(t, state.OwnedBy, "%s must be unmanaged again", ref.Key())
	}
}

// A service that changed hands between the plan and the write is not taken
// over: the write re-checks ownership.
func TestApply_ServiceThatChangedHandsAfterThePlanIsRefused(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	require.NoError(t, c.orch.CreateService(ctx, otherOwned("theirs:1")))

	ref := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp, p: Payloads{Services: map[string]*types.Service{ref.Key(): stateService("", "nginx:2", 1)}}}
	err := a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionUpdate})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no longer owned by this release")

	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionAdopt}),
		"an adopt is allowed to take it")
}

// An --atomic rollback cannot bring back storage that a delete-policy prune
// destroyed, so it reports the volume rather than recreating an empty record.
// A retain-policy volume's storage survives, so its record is restored.
func TestRevert_DoesNotRecreateADeletePolicyVolume(t *testing.T) {
	for _, policy := range []types.ReclaimPolicy{types.ReclaimPolicyDelete, types.ReclaimPolicyRetain} {
		t.Run(string(policy), func(t *testing.T) {
			c, _ := newTestController(t)
			ctx := context.Background()
			stamp := appStamp
			require.NoError(t, c.volumes.Create(ctx, &types.Volume{Name: "data", Namespace: "default",
				StorageClassName: "local", Size: "1Gi", ReclaimPolicy: policy, OwnedBy: &stamp}))

			ref := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
			a := &applier{c: c, stamp: appStamp}
			require.NoError(t, a.Prune(ctx, ref))
			err := a.Revert(ctx, ref)
			_, getErr := c.volumes.Get(ctx, "default", "data")

			if policy == types.ReclaimPolicyDelete {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "storage is gone")
				assert.Error(t, getErr, "no empty record is recreated")
			} else {
				require.NoError(t, err)
				assert.NoError(t, getErr, "a retained volume's record is restored")
			}
		})
	}
}

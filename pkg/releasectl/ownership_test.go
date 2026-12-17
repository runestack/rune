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

	for _, planned := range []string{"", "default/third"} {
		err = a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionAdopt, Owner: planned})
		require.ErrorContains(t, err, "another owner than when this was planned", "planned as owned by %q", planned)
	}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionAdopt, Owner: "default/other"}),
		"an adopt is allowed to take it from the owner in the plan")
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

// A secret, configmap or volume that changed hands after the plan is not
// overwritten: the write re-checks the owner in its transaction. An adopt only
// takes it from the owner in the plan.
func TestApply_NonServiceThatChangedHandsAfterThePlanIsRefused(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	other := &types.OwnedBy{Release: "other", Namespace: "default"}
	sec := secretRef("default", "creds")
	cm := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}
	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	require.NoError(t, c.secrets.Create(ctx, &types.Secret{Name: "creds", Namespace: "default", Type: "static",
		Data: map[string]string{"k": "theirs"}, OwnedBy: other}))
	require.NoError(t, c.configs.Create(ctx, cmRef(cm), &types.Configmap{Name: "cfg", Namespace: "default", OwnedBy: other}))
	require.NoError(t, c.volumes.Create(ctx, &types.Volume{Name: "data", Namespace: "default",
		StorageClassName: "local", Size: "1Gi", OwnedBy: other}))

	a := &applier{c: c, stamp: appStamp, p: Payloads{
		Secrets:    map[string]*types.Secret{sec.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "ours"}}},
		Configmaps: map[string]*types.Configmap{cm.Key(): {Name: "cfg", Namespace: "default"}},
		Volumes:    map[string]*types.Volume{vol.Key(): {Name: "data", Namespace: "default", StorageClassName: "local", Size: "2Gi"}},
	}}
	for _, ref := range []types.OwnerRef{sec, cm, vol} {
		err := a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionUpdate})
		require.Error(t, err, ref.Key())
		assert.Contains(t, err.Error(), "no longer owned by this release")
		state, err := (&liveLookup{c: c}).Lookup(ref)
		require.NoError(t, err)
		assert.Equal(t, other, state.OwnedBy, "%s must be untouched", ref.Key())

		require.ErrorContains(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionAdopt}),
			"another owner than when this was planned", ref.Key())
		require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionAdopt, Owner: "default/other"}), ref.Key())
		state, err = (&liveLookup{c: c}).Lookup(ref)
		require.NoError(t, err)
		assert.True(t, state.OwnedBy.IsRelease("app", "default"), "%s adopted", ref.Key())
	}
	got, err := c.secrets.Get(ctx, "default", "creds")
	require.NoError(t, err)
	assert.Equal(t, "ours", got.Data["k"], "the adopt's data landed")
	vgot, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	assert.Equal(t, "2Gi", vgot.Size)
}

// A refused write leaves nothing to revert: an --atomic rollback must not put
// an earlier copy back over the other owner's resource.
func TestRevert_LeavesAResourceWhoseWriteWasRefused(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	other := &types.OwnedBy{Release: "other", Namespace: "default"}
	sec := secretRef("default", "creds")
	require.NoError(t, c.secrets.Create(ctx, &types.Secret{Name: "creds", Namespace: "default", Type: "static",
		Data: map[string]string{"k": "theirs"}, OwnedBy: other}))

	a := &applier{c: c, stamp: appStamp, p: Payloads{Secrets: map[string]*types.Secret{
		sec.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "ours"}},
	}}}
	require.Error(t, a.Apply(ctx, release.PlannedChange{Ref: sec, Action: release.ActionUpdate}))

	require.NoError(t, c.secrets.Update(ctx, "default", "creds", &types.Secret{Name: "creds", Namespace: "default",
		Type: "static", Data: map[string]string{"k": "theirs-v2"}, OwnedBy: other}))
	require.NoError(t, a.Revert(ctx, sec))

	got, err := c.secrets.Get(ctx, "default", "creds")
	require.NoError(t, err)
	assert.Equal(t, "theirs-v2", got.Data["k"])
	assert.Equal(t, other, got.OwnedBy)
}

// A revert does not put the pre-image back over a resource that changed hands
// after this cast wrote it.
func TestRevert_RefusesAResourceThatChangedHandsAfterTheWrite(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	stamp := appStamp
	cm := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}
	require.NoError(t, c.configs.Create(ctx, cmRef(cm), &types.Configmap{Name: "cfg", Namespace: "default", OwnedBy: &stamp}))

	a := &applier{c: c, stamp: appStamp, p: Payloads{Configmaps: map[string]*types.Configmap{
		cm.Key(): {Name: "cfg", Namespace: "default"},
	}}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: cm, Action: release.ActionUpdate}))

	other := &types.OwnedBy{Release: "other", Namespace: "default"}
	cur, err := c.configs.Get(ctx, "default", "cfg")
	require.NoError(t, err)
	cur.OwnedBy = other
	require.NoError(t, c.configs.Update(ctx, "default", "cfg", cur))

	err = a.Revert(ctx, cm)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not this release's any more")
	got, err := c.configs.Get(ctx, "default", "cfg")
	require.NoError(t, err)
	assert.Equal(t, other, got.OwnedBy)
}

// An --atomic rollback of a volume update restores the cast's own change but
// keeps what the volume controller did since: putting back the old Handle and
// Pending status would provision the volume again.
func TestRevert_VolumeKeepsServerFieldsWrittenAfterTheCast(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	stamp := appStamp
	require.NoError(t, c.volumes.Create(ctx, &types.Volume{Name: "data", Namespace: "default",
		StorageClassName: "local", Size: "1Gi", OwnedBy: &stamp}))
	ref := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}

	a := &applier{c: c, stamp: appStamp, p: Payloads{Volumes: map[string]*types.Volume{
		ref.Key(): {Name: "data", Namespace: "default", StorageClassName: "local", Size: "2Gi"},
	}}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionUpdate}))

	provisioned, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	assert.Equal(t, "2Gi", provisioned.Size)
	provisioned.Handle = "/var/lib/rune/v/default/data"
	provisioned.Status = types.VolumeStatusAvailable
	require.NoError(t, c.volumes.Update(ctx, provisioned))

	require.NoError(t, a.Revert(ctx, ref))
	got, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	assert.Equal(t, "1Gi", got.Size, "the cast's change is reverted")
	assert.Equal(t, provisioned.Handle, got.Handle, "the controller's handle survives")
	assert.Equal(t, types.VolumeStatusAvailable, got.Status)
}

// A create this cast attempted can find the name taken by another writer
// between its lookup and its write. The rollback must not delete theirs.
func TestRevert_LeavesWhatAnotherWriterCreatedUnderTheName(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	other := &types.OwnedBy{Release: "other", Namespace: "default"}
	sec := secretRef("default", "creds")
	require.NoError(t, c.secrets.Create(ctx, &types.Secret{Name: "creds", Namespace: "default", Type: "static",
		Data: map[string]string{"k": "theirs"}, OwnedBy: other}))

	// What Apply records before a create that then fails with "already exists".
	a := &applier{c: c, stamp: appStamp}
	a.capture(sec, preImage{})

	require.NoError(t, a.Revert(ctx, sec), "nothing of this cast's is there to remove")
	got, err := c.secrets.Get(ctx, "default", "creds")
	require.NoError(t, err, "the other writer's secret is not deleted")
	assert.Equal(t, other, got.OwnedBy)
}

// A resource this cast created and another release then adopted is not
// deleted by this cast's rollback. For a volume that delete would reclaim
// its storage.
func TestRevert_LeavesWhatThisCastCreatedButAnotherReleaseAdopted(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	other := &types.OwnedBy{Release: "other", Namespace: "default"}
	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	svc := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp, p: Payloads{
		Volumes:  map[string]*types.Volume{vol.Key(): {Name: "data", Namespace: "default", StorageClassName: "local", Size: "1Gi"}},
		Services: map[string]*types.Service{svc.Key(): stateService("", "nginx:1", 1)},
	}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: vol, Action: release.ActionCreate}))
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: svc, Action: release.ActionCreate}))

	v, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	v.OwnedBy = other
	require.NoError(t, c.volumes.Update(ctx, v))
	s, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	s.Metadata.OwnedBy = other
	putService(t, c, s)

	for _, ref := range []types.OwnerRef{vol, svc} {
		require.NoError(t, a.Revert(ctx, ref), ref.Key())
		state, err := (&liveLookup{c: c}).Lookup(ref)
		require.NoError(t, err)
		assert.True(t, state.Exists, "%s is not deleted", ref.Key())
	}
}

// A cast that would change the class of a volume whose provisioning has
// started is refused before anything is recorded or written. Re-casting the
// same spec still works.
func TestCast_RefusesAClassChangeOnAProvisionedVolume(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: vol}}}
	payload := func(class string) Payloads {
		return Payloads{Volumes: map[string]*types.Volume{vol.Key(): {Name: "data", Namespace: "default", StorageClassName: class, Size: "1Gi"}}}
	}
	_, _, err := c.Cast(ctx, spec, payload("local"))
	require.NoError(t, err)

	provisioned, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	provisioned.Handle, provisioned.Status = "/h", types.VolumeStatusAvailable
	require.NoError(t, c.volumes.Update(ctx, provisioned))
	before, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)

	_, _, err = c.Cast(ctx, spec, payload("fast"))
	require.ErrorIs(t, err, types.ErrStorageClassImmutable)
	assert.Contains(t, err.Error(), "create a new volume")
	got, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	assert.Equal(t, "local", got.StorageClassName, "nothing was written")
	after, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	assert.Equal(t, before.Revision, after.Revision, "no revision was recorded")

	_, _, err = c.Cast(ctx, spec, payload("local"))
	require.NoError(t, err, "re-casting the same class is not a change")
}

// An --atomic revert cannot put back the class a cast changed once the
// volume has started provisioning under the new one: that storage is the new
// class's. The revert is refused rather than filing it under the old class.
func TestRevert_RefusesAClassChangeOnceProvisioningStarted(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	stamp := appStamp
	require.NoError(t, c.volumes.Create(ctx, &types.Volume{Name: "data", Namespace: "default",
		StorageClassName: "local", Size: "1Gi", OwnedBy: &stamp}))
	ref := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	a := &applier{c: c, stamp: appStamp, p: Payloads{Volumes: map[string]*types.Volume{
		ref.Key(): {Name: "data", Namespace: "default", StorageClassName: "fast", Size: "1Gi"},
	}}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionUpdate}))

	provisioning, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	provisioning.Status = types.VolumeStatusProvisioning
	require.NoError(t, c.volumes.Update(ctx, provisioning))

	assert.ErrorIs(t, a.Revert(ctx, ref), types.ErrStorageClassImmutable)
	got, err := c.volumes.Get(ctx, "default", "data")
	require.NoError(t, err)
	assert.Equal(t, "fast", got.StorageClassName)
}

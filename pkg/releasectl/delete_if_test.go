package releasectl

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// restampTarget is a resource a newer revision of the release restamps
// between a prune's or revert's lookup and its delete.
type restampTarget struct {
	kind    types.ResourceType
	create  func(t *testing.T, c *Controller, owner *types.OwnedBy)
	restamp func(t *testing.T, cs *conflictStore, owner *types.OwnedBy)
	exists  func(c *Controller) error
}

func restampTargets() []restampTarget {
	ctx := context.Background()
	return []restampTarget{
		{
			kind: types.ResourceTypeConfigmap,
			create: func(t *testing.T, c *Controller, owner *types.OwnedBy) {
				require.NoError(t, c.configs.Create(ctx, cmRef(types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}), &types.Configmap{
					Name: "cfg", Namespace: "default", Data: map[string]string{"k": "v"}, OwnedBy: owner}))
			},
			restamp: func(t *testing.T, cs *conflictStore, owner *types.OwnedBy) {
				var cur types.Configmap
				require.NoError(t, cs.BadgerStore.Get(ctx, types.ResourceTypeConfigmap, "default", "cfg", &cur))
				cur.OwnedBy = owner
				require.NoError(t, cs.BadgerStore.Update(ctx, types.ResourceTypeConfigmap, "default", "cfg", &cur))
			},
			exists: func(c *Controller) error { _, err := c.configs.Get(ctx, "default", "cfg"); return err },
		},
		{
			kind: types.ResourceTypeSecret,
			create: func(t *testing.T, c *Controller, owner *types.OwnedBy) {
				require.NoError(t, c.secrets.Create(ctx, &types.Secret{
					Name: "cfg", Namespace: "default", Data: map[string]string{"k": "v"}, OwnedBy: owner}))
			},
			restamp: func(t *testing.T, cs *conflictStore, owner *types.OwnedBy) {
				var cur types.StoredSecret
				require.NoError(t, cs.BadgerStore.Get(ctx, types.ResourceTypeSecret, "default", "cfg", &cur))
				cur.OwnedBy = owner
				require.NoError(t, cs.BadgerStore.Update(ctx, types.ResourceTypeSecret, "default", "cfg", &cur))
			},
			exists: func(c *Controller) error { _, err := c.secrets.Get(ctx, "default", "cfg"); return err },
		},
		{
			kind: types.ResourceTypeVolume,
			create: func(t *testing.T, c *Controller, owner *types.OwnedBy) {
				require.NoError(t, c.volumes.Create(ctx, &types.Volume{
					Name: "cfg", Namespace: "default", StorageClassName: "local", OwnedBy: owner}))
			},
			restamp: func(t *testing.T, cs *conflictStore, owner *types.OwnedBy) {
				var cur types.Volume
				require.NoError(t, cs.BadgerStore.Get(ctx, types.ResourceTypeVolume, "default", "cfg", &cur))
				cur.OwnedBy = owner
				require.NoError(t, cs.BadgerStore.Update(ctx, types.ResourceTypeVolume, "default", "cfg", &cur))
			},
			exists: func(c *Controller) error { _, err := c.volumes.Get(ctx, "default", "cfg"); return err },
		},
	}
}

// The lookup sees revision 1's stamp, then revision 2 restamps the resource
// before the delete. Only a check inside the delete's transaction sees it.
func TestApplier_KeepsWhatANewerRevisionRestampsBeforeTheDelete(t *testing.T) {
	older, newer := appStamp, appStamp
	older.Revision, newer.Revision = 1, 2
	for _, tg := range restampTargets() {
		ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
		steps := map[string]func(a *applier) error{
			"prune": func(a *applier) error { return a.Prune(context.Background(), ref) },
			"revert": func(a *applier) error {
				a.pre = map[string]preImage{ref.Key(): {Existed: false}}
				return a.Revert(context.Background(), ref)
			},
		}
		for name, step := range steps {
			t.Run(string(tg.kind)+"/"+name, func(t *testing.T) {
				c, cs := newConflictController(t)
				tg.create(t, c, &older)
				cs.beforeDeleteFunc = func() { tg.restamp(t, cs, &newer) }

				require.NoError(t, step(&applier{c: c, stamp: older}))
				require.NoError(t, tg.exists(c), "the newer revision's %s was deleted", tg.kind)
			})
		}
	}
}

// The same race for a service: revision 2 restamps it after the lookup, and
// the write that marks it for deletion must see that.
func TestApplier_KeepsAServiceANewerRevisionRestampsBeforeTheDelete(t *testing.T) {
	older, newer := appStamp, appStamp
	older.Revision, newer.Revision = 1, 2
	ref := svcRef("default", "web")
	steps := map[string]func(a *applier) error{
		"prune": func(a *applier) error { return a.Prune(context.Background(), ref) },
		"revert": func(a *applier) error {
			a.pre = map[string]preImage{ref.Key(): {Existed: false}}
			return a.Revert(context.Background(), ref)
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			c, cs := newConflictController(t)
			ctx := context.Background()
			require.NoError(t, c.orch.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
				Image: "nginx:1", Scale: 1, Metadata: &types.ServiceMetadata{OwnedBy: &older}}))
			cs.injectFor = types.ResourceTypeService
			cs.inject = func() {
				var cur types.Service
				require.NoError(t, cs.BadgerStore.Get(ctx, types.ResourceTypeService, "default", "web", &cur))
				cur.Metadata.OwnedBy = &newer
				require.NoError(t, cs.BadgerStore.Update(ctx, types.ResourceTypeService, "default", "web", &cur))
			}

			require.NoError(t, step(&applier{c: c, stamp: older}))
			svc, err := c.orch.GetService(ctx, "default", "web")
			require.NoError(t, err)
			require.Nil(t, svc.Metadata.DeletionTimestamp, "the newer revision's service was marked for deletion")
		})
	}
}

func TestApplier_DeletesAServiceThatIsStillOurs(t *testing.T) {
	older := appStamp
	older.Revision = 1
	ref := svcRef("default", "web")
	c, _ := newConflictController(t)
	ctx := context.Background()
	require.NoError(t, c.orch.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1, Metadata: &types.ServiceMetadata{OwnedBy: &older}}))

	require.NoError(t, (&applier{c: c, stamp: older}).Prune(ctx, ref))
	svc, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	require.NotNil(t, svc.Metadata.DeletionTimestamp, "prune left its own service")
}

// The control: with no restamp, the same calls do delete.
func TestApplier_DeletesWhatIsStillOurs(t *testing.T) {
	older := appStamp
	older.Revision = 1
	for _, tg := range restampTargets() {
		ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
		t.Run(string(tg.kind), func(t *testing.T) {
			c, _ := newConflictController(t)
			tg.create(t, c, &older)
			require.NoError(t, (&applier{c: c, stamp: older}).Prune(context.Background(), ref))
			require.Error(t, tg.exists(c), "prune left its own %s", tg.kind)

			tg.create(t, c, &older)
			a := &applier{c: c, stamp: older, pre: map[string]preImage{ref.Key(): {Existed: false}}}
			require.NoError(t, a.Revert(context.Background(), ref))
			require.Error(t, tg.exists(c), "revert left its own %s", tg.kind)
		})
	}
}

// A newer revision adopts the resource during the prune, so the prune keeps
// it. A later rollback of this cast must leave it to its new owner: no error
// while the owner holds it, and no recreating our old copy once the owner has
// deleted it.
func TestApplier_ARollbackLeavesWhatAPruneKept(t *testing.T) {
	older, newer := appStamp, appStamp
	older.Revision, newer.Revision = 1, 2
	for _, tg := range restampTargets() {
		ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
		t.Run(string(tg.kind)+"/adopted", func(t *testing.T) {
			c, cs := newConflictController(t)
			tg.create(t, c, &older)
			cs.beforeDeleteFunc = func() { tg.restamp(t, cs, &newer) }
			a := &applier{c: c, stamp: older}
			require.NoError(t, a.Prune(context.Background(), ref))

			require.NoError(t, a.Revert(context.Background(), ref))
		})
		t.Run(string(tg.kind)+"/adopted-then-deleted", func(t *testing.T) {
			c, cs := newConflictController(t)
			tg.create(t, c, &older)
			cs.beforeDeleteFunc = func() { tg.restamp(t, cs, &newer) }
			a := &applier{c: c, stamp: older}
			require.NoError(t, a.Prune(context.Background(), ref))
			require.NoError(t, cs.BadgerStore.Delete(context.Background(), tg.kind, "default", "cfg"))

			require.NoError(t, a.Revert(context.Background(), ref))
			require.Error(t, tg.exists(c), "the rollback recreated the %s the new owner deleted", tg.kind)
		})
	}
}

// A refused prune drops only the pre-image it took itself. One an earlier
// step of the cast took is still that step's to roll back.
func TestApplier_ARefusedPruneKeepsAnEarlierPreImage(t *testing.T) {
	older, newer := appStamp, appStamp
	older.Revision, newer.Revision = 1, 2
	c, cs := newConflictController(t)
	tg := restampTargets()[0]
	ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
	tg.create(t, c, &older)
	cs.beforeDeleteFunc = func() { tg.restamp(t, cs, &newer) }
	earlier := preImage{Existed: false}
	a := &applier{c: c, stamp: older, pre: map[string]preImage{ref.Key(): earlier}}

	require.NoError(t, a.Prune(context.Background(), ref))
	require.Contains(t, a.pre, ref.Key())
	require.Equal(t, earlier, a.pre[ref.Key()])
}

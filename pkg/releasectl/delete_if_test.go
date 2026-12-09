package releasectl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// restampTarget is a resource another writer changes between a prune's or
// revert's lookup and its delete.
type restampTarget struct {
	kind    types.ResourceType
	create  func(t *testing.T, c *Controller, owner *types.OwnedBy)
	restamp func(t *testing.T, cs *conflictStore, owner *types.OwnedBy)
	// beforeDelete runs f once, after the lookup and the pre-image capture,
	// as the delete reaches the store.
	beforeDelete func(cs *conflictStore, f func())
	// exists is nil while the resource stands and is not being deleted.
	exists func(c *Controller) error
}

func atDeleteFunc(cs *conflictStore, f func()) { cs.beforeDeleteFunc = f }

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
			beforeDelete: atDeleteFunc,
			exists:       func(c *Controller) error { _, err := c.configs.Get(ctx, "default", "cfg"); return err },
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
			beforeDelete: atDeleteFunc,
			exists:       func(c *Controller) error { _, err := c.secrets.Get(ctx, "default", "cfg"); return err },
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
			beforeDelete: atDeleteFunc,
			exists:       func(c *Controller) error { _, err := c.volumes.Get(ctx, "default", "cfg"); return err },
		},
		{
			// A service is deleted by tombstoning it, so the write lands inside
			// the tombstone's UpdateFunc and makes it retry on a fresh read.
			kind: types.ResourceTypeService,
			create: func(t *testing.T, c *Controller, owner *types.OwnedBy) {
				_ = c.orch.(*storeOrchestrator).st.Delete(ctx, types.ResourceTypeService, "default", "cfg")
				require.NoError(t, c.orch.CreateService(ctx, &types.Service{ID: "cfg-id", Name: "cfg", Namespace: "default",
					Image: "nginx:1", Scale: 1, Metadata: &types.ServiceMetadata{OwnedBy: owner}}))
			},
			restamp: func(t *testing.T, cs *conflictStore, owner *types.OwnedBy) {
				var cur types.Service
				require.NoError(t, cs.BadgerStore.Get(ctx, types.ResourceTypeService, "default", "cfg", &cur))
				cur.Metadata.OwnedBy = owner
				require.NoError(t, cs.BadgerStore.Update(ctx, types.ResourceTypeService, "default", "cfg", &cur))
			},
			beforeDelete: func(cs *conflictStore, f func()) {
				cs.injectFor = types.ResourceTypeService
				cs.inject = f
			},
			exists: func(c *Controller) error {
				svc, err := c.orch.GetService(ctx, "default", "cfg")
				if err != nil {
					return err
				}
				if svc.Metadata != nil && svc.Metadata.DeletionTimestamp != nil {
					return errors.New("being deleted")
				}
				return nil
			},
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
				tg.beforeDelete(cs, func() { tg.restamp(t, cs, &newer) })

				require.NoError(t, step(&applier{c: c, stamp: older}))
				require.NoError(t, tg.exists(c), "the newer revision's %s was deleted", tg.kind)
			})
		}
	}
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
			tg.beforeDelete(cs, func() { tg.restamp(t, cs, &newer) })
			a := &applier{c: c, stamp: older}
			require.NoError(t, a.Prune(context.Background(), ref))

			require.NoError(t, a.Revert(context.Background(), ref))
		})
		t.Run(string(tg.kind)+"/adopted-then-deleted", func(t *testing.T) {
			c, cs := newConflictController(t)
			tg.create(t, c, &older)
			tg.beforeDelete(cs, func() { tg.restamp(t, cs, &newer) })
			a := &applier{c: c, stamp: older}
			require.NoError(t, a.Prune(context.Background(), ref))
			require.NoError(t, cs.BadgerStore.Delete(context.Background(), tg.kind, "default", "cfg"))

			require.NoError(t, a.Revert(context.Background(), ref))
			require.Error(t, tg.exists(c), "the rollback recreated the %s the new owner deleted", tg.kind)
		})
	}
}

// Someone else deletes the resource after the prune captured it. The prune
// has nothing left to do, and a rollback must not bring it back.
func TestApplier_APruneOfWhatVanishedRestoresNothing(t *testing.T) {
	older := appStamp
	older.Revision = 1
	for _, tg := range restampTargets() {
		ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
		t.Run(string(tg.kind), func(t *testing.T) {
			c, cs := newConflictController(t)
			tg.create(t, c, &older)
			tg.beforeDelete(cs, func() {
				require.NoError(t, cs.BadgerStore.Delete(context.Background(), tg.kind, "default", "cfg"))
			})
			a := &applier{c: c, stamp: older}
			require.NoError(t, a.Prune(context.Background(), ref))
			require.NotContains(t, a.pre, ref.Key())

			require.NoError(t, a.Revert(context.Background(), ref))
			require.Error(t, tg.exists(c), "the rollback recreated the %s someone else deleted", tg.kind)
		})
	}
}

// Someone else starts deleting the service after the prune captured it. The
// teardown is theirs, so a rollback must not lift it.
func TestApplier_ARollbackLeavesATeardownStartedDuringThePrune(t *testing.T) {
	older := appStamp
	older.Revision = 1
	tg := restampTargets()[3]
	require.Equal(t, types.ResourceTypeService, tg.kind)
	ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
	c, cs := newConflictController(t)
	ctx := context.Background()
	tg.create(t, c, &older)
	tg.beforeDelete(cs, func() {
		var cur types.Service
		require.NoError(t, cs.BadgerStore.Get(ctx, types.ResourceTypeService, "default", "cfg", &cur))
		now := time.Now()
		cur.Metadata.DeletionTimestamp = &now
		require.NoError(t, cs.BadgerStore.Update(ctx, types.ResourceTypeService, "default", "cfg", &cur))
	})
	a := &applier{c: c, stamp: older}
	require.NoError(t, a.Prune(ctx, ref))
	require.NotContains(t, a.pre, ref.Key(), "the prune kept a pre-image for a teardown it did not start")

	require.NoError(t, a.Revert(ctx, ref))
	svc, err := c.orch.GetService(ctx, "default", "cfg")
	require.NoError(t, err)
	require.NotNil(t, svc.Metadata.DeletionTimestamp, "the rollback lifted someone else's teardown")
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
	tg.beforeDelete(cs, func() { tg.restamp(t, cs, &newer) })
	earlier := preImage{Existed: false}
	a := &applier{c: c, stamp: older, pre: map[string]preImage{ref.Key(): earlier}}

	require.NoError(t, a.Prune(context.Background(), ref))
	require.Contains(t, a.pre, ref.Key())
	require.Equal(t, earlier, a.pre[ref.Key()])
}

// A delete that fails is not a resource that is gone, however the error is
// worded: the prune must fail and keep its pre-image, so nothing is orphaned.
// Badger reports a missing value-log file as "file with ID: N not found".
func TestApplier_APruneWhoseDeleteFailsIsNotDone(t *testing.T) {
	older := appStamp
	older.Revision = 1
	failure := errors.New("file with ID: 3 not found")
	for _, tg := range restampTargets() {
		t.Run(string(tg.kind), func(t *testing.T) {
			ref := types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"}
			c, cs := newConflictController(t)
			tg.create(t, c, &older)
			if tg.kind == types.ResourceTypeService {
				c.orch.(*storeOrchestrator).deleteErr = fmt.Errorf("read service default/cfg for deletion: %w", failure)
			} else {
				cs.deleteFuncErr = failure
			}

			a := &applier{c: c, stamp: older}
			require.Error(t, a.Prune(context.Background(), ref))
			require.Contains(t, a.pre, ref.Key())
			require.NoError(t, tg.exists(c))
		})
	}
}

// A read that fails is not a resource that is absent, however it is worded:
// planning it as absent would create over whatever is really there.
func TestLookup_AFailedReadIsNotAbsent(t *testing.T) {
	for _, tg := range restampTargets() {
		t.Run(string(tg.kind), func(t *testing.T) {
			c, cs := newConflictController(t)
			tg.create(t, c, &appStamp)
			cs.getErr, cs.getErrFor = errors.New("file with ID: 3 not found"), tg.kind

			_, err := (&liveLookup{c: c}).Lookup(types.OwnerRef{ResourceType: tg.kind, Namespace: "default", Name: "cfg"})
			require.Error(t, err)
		})
	}
}

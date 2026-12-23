package releasectl

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/reconciler"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// castThatFails drops resources from the release, but never gets to prune them.
func (f *keptFixture) castThatFails(name string, opts func(*release.ReleaseSpec), resources ...any) {
	f.t.Helper()
	f.orch.failed = "db"
	_, err := f.cast(name, opts, resources...)
	require.Error(f.t, err)
	f.orch.failed = ""
}

func actionOn(plan *release.Plan, ref types.OwnerRef) release.Action {
	for _, ch := range plan.Changes {
		if ch.Ref == ref {
			return ch.Action
		}
	}
	return ""
}

func TestCast_RemovesWhatAFailedCastLeft(t *testing.T) {
	shared, db := volRef("shared"), svcRef("default", "db")
	setup := func(t *testing.T, atomic bool) *keptFixture {
		f := newKeptFixture(t)
		_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("shared"))
		require.NoError(t, err)
		f.castThatFails("app", func(s *release.ReleaseSpec) { s.Atomic = atomic }, f.service("db", 1))
		require.NotNil(t, f.volume("shared"))
		return f
	}

	t.Run("by the next cast, which says so", func(t *testing.T) {
		f := setup(t, false)
		plan := f.preview("app", f.service("db", 1))
		require.True(t, plan.HasPrune(), "so that the caller is asked")
		require.Equal(t, release.ActionPrune, actionOn(plan, shared))
		require.Equal(t, []string{"left over from an earlier cast that didn't finish"}, notesOf(plan, shared))
		_, err := f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		require.Nil(t, f.volume("shared"))
		require.Empty(t, f.release("app").PendingPrune)
	})
	t.Run("unless the failed one was rolled back", func(t *testing.T) {
		f := setup(t, true)
		require.Contains(t, f.release("app").Owns, shared)
		require.Empty(t, f.release("app").PendingPrune)
		plan := f.preview("app", f.service("db", 1))
		require.Equal(t, release.ActionPrune, actionOn(plan, shared))
		require.Empty(t, notesOf(plan, shared))
	})
	t.Run("unless someone keeps the volume", func(t *testing.T) {
		f := setup(t, false)
		_, err := f.c.volumes.Keep(f.ctx, "default", "shared", false)
		require.NoError(t, err)
		_, err = f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		require.Equal(t, []string{"shared"}, f.marked("shared"))
		require.Empty(t, f.release("app").PendingPrune)
	})
	t.Run("unless another release has it now", func(t *testing.T) {
		f := setup(t, false)
		_, err := f.cast("other", adopting, declaredVolume("shared"))
		require.NoError(t, err)
		require.Empty(t, actionOn(f.preview("app", f.service("db", 1)), shared))
		_, err = f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		_, err = f.uninstall("app", false)
		require.NoError(t, err)
		require.True(t, f.volume("shared").OwnedBy.IsRelease("other", "default"))
	})
	t.Run("unless the files have it again", func(t *testing.T) {
		f := setup(t, false)
		_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("shared"))
		require.NoError(t, err)
		require.NotNil(t, f.volume("shared"))
		require.ElementsMatch(t, []types.OwnerRef{db, shared}, f.release("app").Owns)
		require.Empty(t, f.release("app").PendingPrune)
	})
	t.Run("by a delete of the release", func(t *testing.T) {
		f := setup(t, false)
		_, err := f.uninstall("app", false)
		require.NoError(t, err)
		require.Nil(t, f.volume("shared"))
	})
	t.Run("but not if that keeps the volumes", func(t *testing.T) {
		f := setup(t, false)
		kept, err := f.uninstall("app", true)
		require.NoError(t, err)
		require.Equal(t, []string{"shared"}, kept)
	})
}

// The volume was to go back to its service, which still uses it.
func TestCast_AFailedCastLeavesAVolumeToItsService(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	f.castThatFails("app", nil, f.service("db", 1))
	require.NotNil(t, f.volume("data-db-0").OwnedBy)
	require.Empty(t, f.release("app").PendingPrune)
	strays, err := f.c.Strays(f.ctx, f.release("app"))
	require.NoError(t, err)
	require.Empty(t, strays)
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.Nil(t, f.volume("data-db-0").OwnedBy)
}

// The failed cast dropped the service along with its volume. Deleting the release
// then does what it would have done before that cast.
func TestUninstall_AfterAFailedCastThatDroppedAService(t *testing.T) {
	setup := func(t *testing.T) *keptFixture {
		f := newKeptFixture(t)
		old := f.service("old", 1)
		old.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyRetain
		f.made("data-old-0", "default/old")
		_, err := f.cast("app", adopting, f.service("db", 1), old, declaredVolume("data-old-0"))
		require.NoError(t, err)
		return f
	}
	t.Run("the file's policy still holds", func(t *testing.T) {
		f := setup(t)
		f.castThatFails("app", nil, f.service("db", 1))
		_, err := f.uninstall("app", false)
		require.NoError(t, err)
		require.Nil(t, f.volume("data-old-0"))
	})
	t.Run("the volume can be kept", func(t *testing.T) {
		f := setup(t)
		f.castThatFails("app", nil, f.service("db", 1))
		var order []string
		f.orch.before = func(req *types.DeletionRequest) error { order = append(order, req.Name); return nil }
		kept, err := f.uninstall("app", true)
		require.NoError(t, err)
		require.Equal(t, []string{"data-old-0"}, kept)
		require.ElementsMatch(t, []string{"db", "old"}, order, "each once")
	})
	t.Run("the volume was dropped first", func(t *testing.T) {
		f := setup(t)
		old := f.service("old", 1)
		f.castThatFails("app", nil, f.service("db", 1), old)
		f.castThatFails("app", nil, f.service("db", 1))
		_, err := f.uninstall("app", false)
		require.NoError(t, err)
		require.Nil(t, f.volume("data-old-0").OwnedBy, "it goes with its service")
	})
}

// A failed cast stopped declaring the volume, which should go back to the service
// that made it. The record doesn't list it any more.
func TestCast_DeletesADroppedVolumeWithItsService(t *testing.T) {
	for _, policy := range []types.ReclaimPolicy{types.ReclaimPolicyDelete, types.ReclaimPolicyRetain} {
		f := newKeptFixture(t)
		f.made("data-old-0", "default/old")
		old := func(scale int) *types.Service {
			s := f.service("old", scale)
			s.Volumes[0].ClaimTemplate.ReclaimPolicy = policy
			return s
		}
		_, err := f.cast("app", adopting, f.service("db", 1), old(1), declaredVolume("data-old-0"))
		require.NoError(t, err)
		f.castThatFails("app", nil, f.service("db", 1), old(1))
		_, err = f.cast("app", nil, f.service("db", 1), old(0)) // paused, so it gets nothing back yet
		require.NoError(t, err)
		require.NotNil(t, f.volume("data-old-0").OwnedBy)

		_, err = f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		require.True(t, f.volume("data-old-0").MadeBy("default/old"), "the service's teardown takes it along")
		require.Equal(t, policy, f.volume("data-old-0").ReclaimPolicy)
	}
}

// Without the service, nothing would delete its volume.
func TestPrune_LeavesTheServiceIfTheDiskIsFull(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st, orch, ctx := store.OpenTestBadgerStore(t, &free), orchestrator.NewFakeOrchestrator(), context.Background()
	a := &applier{c: NewController(orch, st, log.NewTestLogger()), stamp: types.OwnedBy{Release: "app", Namespace: "default"}}
	old := validPayload()
	old.Name, old.Metadata = "old", &types.ServiceMetadata{OwnedBy: &a.stamp}
	require.NoError(t, orch.CreateService(ctx, old))
	vol := declaredVolume("data-old-0")
	vol.OwnerService, vol.OwnedBy = "default/old", &a.stamp
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))

	free.Store(100)
	require.ErrorIs(t, a.Prune(ctx, svcRef("default", "old")), store.ErrDiskSpace)
	_, err := orch.GetService(ctx, "default", "old")
	require.NoError(t, err)

	free.Store(2000)
	require.NoError(t, a.Prune(ctx, svcRef("default", "old")))
	_, err = orch.GetService(ctx, "default", "old")
	require.Error(t, err)
	got, err := a.c.volumes.Get(ctx, "default", vol.Name)
	require.NoError(t, err)
	require.True(t, got.MadeBy("default/old"), "the service's teardown takes it along")
}

func TestUninstall_KeepsAPendingVolumeInAnotherNamespace(t *testing.T) {
	f := newKeptFixture(t)
	f.made("unrelated", "")
	db, ref := svcRef("default", "db"), types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "b", Name: "shared"}
	vol := declaredVolume("shared")
	vol.Namespace = "b"
	_, _, err := f.c.Cast(f.ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: db}, {Ref: ref}}},
		Payloads{Services: map[string]*types.Service{db.Key(): f.service("db", 1)}, Volumes: map[string]*types.Volume{ref.Key(): vol}})
	require.NoError(t, err)
	f.castThatFails("app", nil, f.service("db", 1))
	kept, err := f.uninstall("app", true)
	require.NoError(t, err)
	require.Equal(t, []string{"shared"}, kept)
	vol, err = f.c.volumes.Get(f.ctx, "b", "shared")
	require.NoError(t, err)
	require.NotNil(t, vol.Kept)
}

// What a failed cast on an older server left isn't on any list.
func TestStrays(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("listed"))
	require.NoError(t, err)
	f.castThatFails("app", nil, f.service("db", 1)) // listed is still to be removed
	rel := f.release("app")
	require.Len(t, rel.PendingPrune, 1)

	ours := &types.OwnedBy{Release: "app", Namespace: "default"}
	volume := func(name string, owner *types.OwnedBy, kept bool) {
		v := declaredVolume(name)
		v.OwnedBy = owner
		if kept {
			v.Kept = &types.VolumeKept{}
		}
		require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", name, v))
	}
	volume("stray", ours, false)
	volume("kept", ours, true)
	volume("unowned", nil, false)
	volume("others", &types.OwnedBy{Release: "app", Namespace: "prod"}, false)
	volume("unclear", &types.OwnedBy{Release: "app"}, false) // that of either release
	dropped := declaredVolume("dropped-db-0")                // from a claimTemplate that db had; it goes with db
	dropped.OwnedBy, dropped.OwnerService = ours, "default/db"
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", dropped.Name, dropped))
	volume("claimed", ours, false)
	require.NoError(t, f.c.orch.CreateService(f.ctx, claiming("web", "claimed")))
	volume("data-found-0", ours, false) // by a claimTemplate that didn't make it
	require.NoError(t, f.c.orch.CreateService(f.ctx, f.service("found", 0)))
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeConfigmap, "b", "cfg", &types.Configmap{Name: "cfg", Namespace: "b", OwnedBy: ours}))
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeSecret, "default", "key", &types.StoredSecret{Name: "key", Namespace: "default", OwnedBy: ours}))
	for name, going := range map[string]bool{"old": false, "going": true} {
		s := f.service(name, 1)
		s.Metadata = &types.ServiceMetadata{OwnedBy: ours}
		if going {
			s.Metadata.DeletionTimestamp = &rel.CreatedAt
		}
		require.NoError(t, f.c.orch.CreateService(f.ctx, s))
	}

	got, err := f.c.Strays(f.ctx, rel)
	require.NoError(t, err)
	want := []types.OwnerRef{{ResourceType: types.ResourceTypeConfigmap, Namespace: "b", Name: "cfg"},
		{ResourceType: types.ResourceTypeSecret, Namespace: "default", Name: "key"}, svcRef("default", "old"), volRef("stray")}
	require.Equal(t, want, got)

	f.c.SetAdmission(authz.NewGate(volumeRights{}))
	got, err = f.c.Strays(authctx.WithSubject(f.ctx, "ci"), rel)
	require.NoError(t, err)
	require.Equal(t, want[:3], got, "only what the caller may read")
}

func TestStrays_None(t *testing.T) {
	f := newKeptFixture(t)
	got, err := f.c.Strays(f.ctx, &types.Release{Name: "app", Namespace: "default"})
	require.NoError(t, err)
	require.Empty(t, got)
}

// A cast can start after the release was read.
func TestStrays_ReadsTheReleaseAgain(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	before := f.release("app")
	_, err = f.cast("app", nil, f.service("db", 1), f.service("web", 1), declaredVolume("new"))
	require.NoError(t, err)
	got, err := f.c.Strays(f.ctx, before)
	require.NoError(t, err)
	require.Empty(t, got)
	_, err = f.cast("app", nil, f.service("db", 1), f.service("web", 1), declaredVolume("new"))
	require.NoError(t, err)
	require.NoError(t, f.c.releases.Delete(f.ctx, "default", "app"))
	got, err = f.c.Strays(f.ctx, before)
	require.NoError(t, err)
	require.Empty(t, got, "nor if it is gone")
}

// teardown runs what the server does once services are deleted. The fake
// orchestrator has them outside the store.
func (f *keptFixture) teardown(deleted *types.Service, others ...*types.Service) {
	f.t.Helper()
	now := time.Now()
	deleted.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now, Finalizers: []types.FinalizerType{types.FinalizerTypeVolumeCleanup}}
	for _, svc := range append(others, deleted) {
		require.NoError(f.t, f.st.Create(f.ctx, types.ResourceTypeService, svc.Namespace, svc.Name, svc))
	}
	require.NoError(f.t, reconciler.New(f.st, nil, nil, log.NewTestLogger()).SyncService(f.ctx, deleted.Namespace+"/"+deleted.Name))
}

// The volume goes back to its service, which is then deleted, but another release
// has a paused service that needs it.
func TestCast_KeepsADroppedVolumeThatAnotherReleaseNeeds(t *testing.T) {
	for name, needed := range map[string]bool{"needed": true, "not needed": false} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			f.made("data-old-0", "default/old")
			old := f.service("old", 1)
			_, err := f.cast("app", adopting, f.service("db", 1), old, declaredVolume("data-old-0"))
			require.NoError(t, err)
			f.castThatFails("app", nil, f.service("db", 1), old)
			paused := claiming("web", "data-old-0")
			paused.Scale = 0
			if !needed {
				paused.Volumes = nil
			}
			_, err = f.cast("other", nil, paused)
			require.NoError(t, err)

			plan, err := f.cast("app", nil, f.service("db", 1))
			require.NoError(t, err)
			f.teardown(f.service("old", 1), deepCopy(paused))
			if !needed {
				require.Nil(t, f.volume("data-old-0"))
				return
			}
			require.Equal(t, []string{"data-old-0"}, f.marked("data-old-0"))
			require.Equal(t, []string{"volume default/data-old-0 stays: service default/web of release default/other needs it"}, notesOf(plan, svcRef("default", "old")))
		})
	}
}

// Deleting the release deletes what a failed cast left, too.
func TestUninstall_RefusesForAPendingVolumeThatIsNeeded(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), claiming("own", "shared"), declaredVolume("shared"))
	require.NoError(t, err)
	f.castThatFails("app", nil, f.service("db", 1))
	require.Contains(t, f.release("app").PendingPrune, volRef("shared"))
	_, err = f.cast("other", nil, claiming("web", "shared"))
	require.NoError(t, err)
	_, err = f.uninstall("app", false)
	require.ErrorIs(t, err, types.ErrVolumesNeeded)
	require.ErrorContains(t, err, "service default/web of release default/other needs volume default/shared.")

	_, err = f.uninstall("other", false)
	require.NoError(t, err)
	_, err = f.uninstall("app", false)
	require.NoError(t, err)
	require.Nil(t, f.volume("shared"))
}

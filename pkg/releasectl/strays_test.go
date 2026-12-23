package releasectl

import (
	"testing"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/release"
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

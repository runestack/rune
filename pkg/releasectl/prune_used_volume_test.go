package releasectl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

func adopting(s *release.ReleaseSpec) { s.Options.Adopt = true }

func claiming(name, volume string) *types.Service {
	s := validPayload()
	s.Name = name
	s.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/d", Claim: &types.VolumeClaim{Name: volume}}}
	return s
}

// preview is the plan that a client asks for before it casts resources.
func (f *keptFixture) preview(name string, resources ...any) *release.Plan {
	f.t.Helper()
	spec := release.ReleaseSpec{Name: name, Namespace: "default", Mounts: map[string][]types.OwnerRef{}}
	for _, r := range resources {
		switch r := r.(type) {
		case *types.Service:
			ref := svcRef("default", r.Name)
			spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
			spec.Mounts[ref.Key()] = r.MountedVolumes()
		case *types.Volume:
			spec.Resources = append(spec.Resources, release.DesiredResource{Ref: volRef(r.Name)})
		}
	}
	plan, err := f.c.Plan(f.ctx, spec)
	require.NoError(f.t, err)
	return plan
}

func (f *keptFixture) volume(name string) *types.Volume {
	f.t.Helper()
	v, err := f.c.volumes.Get(f.ctx, "default", name)
	if err != nil {
		require.ErrorIs(f.t, err, store.ErrNotFound)
		return nil
	}
	return v
}

// The release declared the volume for a while. The service that made it has
// its data, whether it mounts it right now or not.
func TestCast_AVolumeGoesBackToTheServiceThatMadeIt(t *testing.T) {
	for name, change := range map[string]func(*types.Service){
		"mounted":          func(*types.Service) {},
		"paused":           func(s *types.Service) { s.Scale = 0 },
		"template dropped": func(s *types.Service) { s.Volumes = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			f.made("data-db-0", "default/db")
			_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
			require.NoError(t, err)
			require.NotNil(t, f.volume("data-db-0").OwnedBy)

			svc := f.service("db", 1)
			change(svc)
			shown := f.preview("app", svc)
			require.False(t, shown.HasPrune())
			note := "volume default/data-db-0 isn't declared any more; it stays, and goes with this service from now on"
			require.Contains(t, notesOf(shown, svcRef("default", "db")), note)

			plan, err := f.cast("app", func(s *release.ReleaseSpec) { s.Expected = shown }, svc)
			require.NoError(t, err)
			require.Contains(t, notesOf(plan, svcRef("default", "db")), note)
			v := f.volume("data-db-0")
			require.NotNil(t, v)
			require.True(t, v.MadeBy("default/db"))
			require.Equal(t, []types.OwnerRef{svcRef("default", "db")}, f.release("app").Owns)
		})
	}
}

// Nothing is deleted, so it may be detached.
func TestCast_AVolumeGoesBackAfterADetachedCast(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	_, err = f.cast("app", func(s *release.ReleaseSpec) { s.Detach = true }, f.service("db", 1))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return f.volume("data-db-0").OwnedBy == nil }, 10*time.Second, 10*time.Millisecond)
}

// Whoever may not read volumes doesn't learn its name.
func TestPlan_NamesAReturnedVolumeOnlyToReaders(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	f.c.SetAdmission(authz.NewGate(noVolumes{}))
	f.ctx = authctx.WithSubject(f.ctx, "ci")
	require.Empty(t, notesOf(f.preview("app", f.service("db", 1)), svcRef("default", "db")))
}

// Until the cast is deployed, a rollback may need the declaration.
func TestCast_AFailedCastGivesNoVolumeBack(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	f.orch.failed = "db"
	_, err = f.cast("app", nil, f.service("db", 1))
	require.Error(t, err)
	require.NotNil(t, f.volume("data-db-0").OwnedBy)
}

func TestCast_RefusesToDeleteAVolumeThatItUses(t *testing.T) {
	paused := claiming("web", "shared")
	paused.Scale = 0
	byName := claiming("web", "default/shared")
	for name, svc := range map[string]*types.Service{"claim": claiming("web", "shared"), "claim with a namespace": byName, "paused": paused} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			_, err := f.cast("app", nil, svc, declaredVolume("shared"))
			require.NoError(t, err)
			before := f.release("app")

			shown := f.preview("app", svc)
			require.False(t, shown.Applyable())
			_, err = f.cast("app", nil, svc)
			require.ErrorIs(t, err, release.ErrVolumeInUse)
			require.ErrorContains(t, err, "service default/web still uses it")
			require.Equal(t, before, f.release("app"))
			require.NotNil(t, f.volume("shared").OwnedBy)

			// What the error suggests.
			_, err = f.cast("vols", adopting, declaredVolume("shared"))
			require.NoError(t, err)
			require.True(t, f.preview("app", svc).Applyable())
			_, err = f.cast("app", nil, svc)
			require.NoError(t, err)
			require.True(t, f.volume("shared").OwnedBy.IsRelease("vols", "default"))
		})
	}
}

// A volume declared first, then found by a claimTemplate of that name.
func TestCast_RefusesForAVolumeOfATemplateThatDidNotMakeIt(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	require.False(t, f.preview("app", f.service("db", 1)).Applyable())
	_, err = f.cast("app", nil, f.service("db", 1))
	require.ErrorIs(t, err, release.ErrVolumeInUse)
}

func TestCast_StillPrunesAVolumeThatItDoesNotUse(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"), claiming("web", "shared"), declaredVolume("shared"))
	require.NoError(t, err)
	other := claiming("web", "another")
	require.Equal(t, 3, f.preview("app", other).Counts()[release.ActionPrune])
	_, err = f.cast("app", nil, other)
	require.NoError(t, err)
	require.Nil(t, f.volume("shared"))
	require.Nil(t, f.volume("data-db-0"), "its service goes too")
}

// Nothing is left to lose, and the cast must not be stuck.
func TestCast_AMissingVolumeIsNoReasonToRefuse(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, claiming("web", "shared"), declaredVolume("shared"))
	require.NoError(t, err)
	require.NoError(t, f.st.Delete(f.ctx, types.ResourceTypeVolume, "default", "shared"))
	require.True(t, f.preview("app", claiming("web", "shared")).Applyable())
	_, err = f.cast("app", nil, claiming("web", "shared"))
	require.NoError(t, err)
}

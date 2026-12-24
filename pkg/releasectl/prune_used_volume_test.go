package releasectl

import (
	"sync/atomic"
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
	plan, err := f.tryPreview(name, resources...)
	require.NoError(f.t, err)
	return plan
}

func (f *keptFixture) tryPreview(name string, resources ...any) (*release.Plan, error) {
	services := map[string]*types.Service{}
	spec := release.ReleaseSpec{Name: name, Namespace: "default"}
	for _, r := range resources {
		switch r := r.(type) {
		case *types.Service:
			ref := svcRef("default", r.Name)
			spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
			services[ref.Key()] = r
		case *types.Volume:
			spec.Resources = append(spec.Resources, release.DesiredResource{Ref: volRef(r.Name)})
		}
	}
	spec.Options.Uses = release.UsesOf(services)
	return f.c.Plan(f.ctx, spec)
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
	template := func(p types.ReclaimPolicy) func(*types.Service) {
		return func(s *types.Service) { s.Volumes[0].ClaimTemplate.ReclaimPolicy = p }
	}
	for name, tc := range map[string]struct {
		change         func(*types.Service)
		declared, want types.ReclaimPolicy
	}{
		"mounted":          {func(*types.Service) {}, types.ReclaimPolicyDelete, types.ReclaimPolicyDelete},
		"retain":           {template(types.ReclaimPolicyRetain), types.ReclaimPolicyDelete, types.ReclaimPolicyRetain},
		"default policy":   {template(""), types.ReclaimPolicyDelete, types.ReclaimPolicyRetain},
		"declared retain":  {template(types.ReclaimPolicyDelete), types.ReclaimPolicyRetain, types.ReclaimPolicyRetain},
		"paused":           {func(s *types.Service) { s.Scale = 0 }, types.ReclaimPolicyDelete, types.ReclaimPolicyDelete},
		"template dropped": {func(s *types.Service) { s.Volumes = nil }, types.ReclaimPolicyDelete, types.ReclaimPolicyDelete},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			f.made("data-db-0", "default/db")
			declared := declaredVolume("data-db-0")
			declared.ReclaimPolicy = tc.declared
			_, err := f.cast("app", adopting, f.service("db", 1), declared)
			require.NoError(t, err)
			require.NotNil(t, f.volume("data-db-0").OwnedBy)

			svc := f.service("db", 1)
			tc.change(svc)
			shown := f.preview("app", svc)
			require.False(t, shown.HasPrune())
			note := "volume default/data-db-0 isn't declared any more; it stays, and goes with this service from now on"
			if tc.want != tc.declared {
				note += ", with the claimTemplate's reclaimPolicy, retain"
			}
			require.Contains(t, notesOf(shown, svcRef("default", "db")), note)

			plan, err := f.cast("app", func(s *release.ReleaseSpec) { s.Expected = shown }, svc)
			require.NoError(t, err)
			require.Contains(t, notesOf(plan, svcRef("default", "db")), note)
			v := f.volume("data-db-0")
			require.NotNil(t, v)
			require.True(t, v.MadeBy("default/db"))
			require.Equal(t, tc.want, v.ReclaimPolicy)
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

// Once the volume goes with its service, deleting the service deletes it. So
// this takes the right to change volumes.
func TestCast_GivingAVolumeBackTakesTheRightToIt(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	f.ctx = authctx.WithSubject(f.ctx, "ci")
	f.c.SetAdmission(authz.NewGate(noVolumes{}))
	_, err = f.tryPreview("app", f.service("db", 1))
	require.True(t, authz.IsDenied(err), "got %v", err)
	_, err = f.cast("app", nil, f.service("db", 1))
	require.True(t, authz.IsDenied(err), "got %v", err)
	require.NotNil(t, f.volume("data-db-0").OwnedBy)
	require.Contains(t, f.release("app").Owns, volRef("data-db-0"))
}

// No prune deletes it, so there is nothing to refuse.
func TestCast_AKeptVolumeIsNoReasonToRefuse(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, claiming("web", "shared"), declaredVolume("shared"))
	require.NoError(t, err)
	_, err = f.c.volumes.Keep(f.ctx, "default", "shared", false)
	require.NoError(t, err)
	require.True(t, f.preview("app", claiming("web", "shared")).Applyable())
	_, err = f.cast("app", nil, claiming("web", "shared"))
	require.NoError(t, err)
	require.Equal(t, []string{"shared"}, f.marked("shared"))
}

// Its mark ends with the template's policy, as for any volume of the service.
func TestCast_AKeptVolumeGoesBackToo(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("app", adopting, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	_, err = f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
	require.NoError(t, err)
	paused := f.service("db", 0)
	_, err = f.cast("app", nil, paused)
	require.NoError(t, err)
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"), "a paused service doesn't use it yet")
	require.True(t, f.volume("data-db-0").MadeBy("default/db"))
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.Nil(t, f.volume("data-db-0").Kept)
	require.Equal(t, types.ReclaimPolicyDelete, f.volume("data-db-0").ReclaimPolicy)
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
			require.ErrorContains(t, err, "service default/web still needs it")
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

func TestCast_RefusesToDeleteAVolumeThatAnotherReleaseUses(t *testing.T) {
	paused := claiming("web", "shared")
	paused.Scale = 0
	for name, svc := range map[string]*types.Service{"claim": claiming("web", "shared"), "paused": paused} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			_, err := f.cast("app", nil, declaredVolume("shared"), claiming("own", "shared"))
			require.NoError(t, err)
			_, err = f.cast("other", nil, svc)
			require.NoError(t, err)

			shown := f.preview("app", f.service("db", 1)) // it deletes the service "own"
			require.False(t, shown.Applyable())
			_, err = f.cast("app", nil, f.service("db", 1))
			require.ErrorIs(t, err, release.ErrVolumeInUse)
			require.ErrorContains(t, err, "but service default/web of release default/other still needs it")
			require.NotNil(t, f.volume("shared"))

			_, err = f.uninstall("other", false)
			require.NoError(t, err)
			_, err = f.cast("app", nil, f.service("db", 1))
			require.NoError(t, err)
			require.Nil(t, f.volume("shared"))
		})
	}
}

func TestFindOtherUsers(t *testing.T) {
	elsewhere := claiming("web", "default/shared")
	elsewhere.Namespace = "prod"
	sameName := claiming("web", "shared")
	sameName.Namespace = "prod"
	deleted := claiming("web", "shared")
	now := time.Now()
	deleted.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now}
	template := newKeptFixture(t).service("db", 0)
	otherTemplate := newKeptFixture(t).service("db", 1)
	otherTemplate.Namespace = "prod"
	for name, tc := range map[string]struct {
		svc    *types.Service
		volume string
		kept   bool
		denied bool
		want   string // the user, or empty if there is no conflict
	}{
		"no release":             {svc: claiming("web", "shared"), volume: "shared", want: "service default/web still"},
		"from another namespace": {svc: elsewhere, volume: "shared", want: "service prod/web still"},
		"one that is hidden":     {svc: elsewhere, volume: "shared", denied: true, want: "a service that you may not see still"},
		"another volume":         {svc: sameName, volume: "shared"},
		"template":               {svc: template, volume: "data-db-3", want: "service default/db still"},
		"template elsewhere":     {svc: otherTemplate, volume: "data-db-0"},
		"kept":                   {svc: claiming("web", "shared"), volume: "shared", kept: true},
		"service being deleted":  {svc: deleted, volume: "shared"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			v := declaredVolume(tc.volume)
			if tc.kept {
				v.Keep(now)
			}
			require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", v.Name, v))
			require.NoError(t, f.orch.CreateService(f.ctx, deepCopy(tc.svc)))
			if tc.denied {
				f.c.SetAdmission(authz.NewGate(castScoped{})) // only in default
			}
			plan := &release.Plan{Changes: []release.PlannedChange{{Ref: volRef(tc.volume), Action: release.ActionPrune}, {Ref: volRef("gone"), Action: release.ActionPrune}}}
			require.NoError(t, f.c.findOtherUsers(authctx.WithSubject(f.ctx, "ci"), plan))
			require.Nil(t, plan.Changes[1].Conflict)
			if tc.want == "" {
				require.Nil(t, plan.Changes[0].Conflict)
				return
			}
			require.Contains(t, plan.Changes[0].Conflict.Reason, tc.want)
		})
	}
}

// A volume declared first, then found by a claimTemplate of that name. No service
// made it, but the one with the template is the only one it can go to.
func TestCast_AVolumeDeclaredFirstGoesToTheTemplatesService(t *testing.T) {
	for _, scale := range []int{1, 0} {
		for _, kept := range []bool{false, true} {
			f := newKeptFixture(t)
			_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("data-db-0"))
			require.NoError(t, err)
			if kept {
				_, err = f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
				require.NoError(t, err)
			}
			shown := f.preview("app", f.service("db", scale))
			require.True(t, shown.Applyable())
			require.Contains(t, notesOf(shown, svcRef("default", "db")), "volume default/data-db-0 isn't declared any more; it stays, and goes with this service from now on")
			_, err = f.cast("app", nil, f.service("db", scale))
			require.NoError(t, err)
			require.True(t, f.volume("data-db-0").MadeBy("default/db"))
			require.Equal(t, kept && scale == 0, f.volume("data-db-0").Kept != nil)

			_, err = f.cast("app", nil, f.service("db", scale))
			require.NoError(t, err, "nothing is left of the declaration")
		}
	}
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

// Another release's cast claims the volume while this one waits for its services.
func TestCast_KeepsAVolumeThatIsNeededMeanwhile(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, declaredVolume("shared"), declaredVolume("unused"), claiming("own", "shared"))
	require.NoError(t, err)
	paused := claiming("web", "shared")
	paused.Scale = 0
	f.orch.verifying = func() { require.NoError(t, f.orch.CreateService(f.ctx, paused)) }
	plan, err := f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.Nil(t, f.volume("unused"))
	require.Equal(t, []string{"shared"}, f.marked("shared"))
	require.True(t, f.volume("shared").Kept.Leftover)
	require.Contains(t, f.volume("shared").Kept.Why(), "as another service needed it")
	require.Contains(t, notesOf(plan, volRef("shared")), "service default/web needs it")
}

// The service's teardown keeps such a volume; the plan says so before.
func TestPlan_NamesWhoNeedsAVolumeOfADeletedService(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	f.made("data-db-1", "default/db")
	_, err = f.cast("other", nil, claiming("web", "data-db-0"))
	require.NoError(t, err)
	plan := f.preview("app", f.service("new", 1))
	require.True(t, plan.Applyable())
	require.Equal(t, []string{"volume default/data-db-0 stays: service default/web of release default/other needs it"}, notesOf(plan, svcRef("default", "db")))

	f.c.SetAdmission(authz.NewGate(volumeRights{}))
	f.ctx = authctx.WithSubject(f.ctx, "ci")
	require.Empty(t, notesOf(f.preview("app", f.service("new", 1)), svcRef("default", "db")))
}

func TestUninstall_RefusesIfAnotherServiceNeedsAVolume(t *testing.T) {
	for name, volume := range map[string]string{"declared": "shared", "made": "data-db-0"} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			_, err := f.cast("app", nil, declaredVolume("shared"), f.service("db", 1), claiming("own", "shared"))
			require.NoError(t, err)
			f.made("data-db-0", "default/db")
			paused := claiming("web", volume)
			paused.Scale = 0
			_, err = f.cast("other", nil, paused)
			require.NoError(t, err)

			_, err = f.uninstall("app", false)
			require.ErrorIs(t, err, types.ErrVolumesNeeded)
			require.ErrorContains(t, err, "service default/web of release default/other needs volume default/"+volume)
			require.Equal(t, types.ReleaseStatusDeployed, f.release("app").Status)
			_, err = f.orch.GetService(f.ctx, "default", "db")
			require.NoError(t, err)

			kept, err := f.uninstall("app", true)
			require.NoError(t, err)
			require.Contains(t, kept, volume)
			require.NotNil(t, f.volume(volume))
		})
	}
}

func TestUninstall_KeepsAVolumeThatIsNeededMeanwhile(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, declaredVolume("shared"), claiming("own", "shared"))
	require.NoError(t, err)
	f.orch.before = func(*types.DeletionRequest) error {
		f.orch.before = nil
		return f.orch.CreateService(f.ctx, claiming("web", "shared"))
	}
	kept, err := f.uninstall("app", false)
	require.NoError(t, err)
	require.Equal(t, []string{"shared"}, kept)
	require.Equal(t, []string{"shared"}, f.marked("shared"))
}

// The service comes while the uninstall waits for space.
func TestUninstall_LooksWhoNeedsAVolumeAfterAFullDisk(t *testing.T) {
	f := newKeptFixture(t)
	var free atomic.Uint64
	free.Store(2000)
	f.st.SetDiskGuard(store.NewTestDiskGuard(&free))
	_, err := f.cast("app", nil, declaredVolume("shared"), claiming("own", "shared"))
	require.NoError(t, err)
	full := make(chan struct{})
	f.orch.before = func(*types.DeletionRequest) error {
		free.Store(100)
		close(full)
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- f.c.Uninstall(f.ctx, "default", "app", UninstallOptions{}) }()
	<-full
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, f.orch.CreateService(f.ctx, claiming("web", "shared")))
	free.Store(2000)
	require.NoError(t, <-done)
	require.Equal(t, []string{"shared"}, f.marked("shared"))
}

func TestUninstall_DeletesNoVolumeIfItCannotTellWhoNeedsIt(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, declaredVolume("shared"), claiming("own", "shared"))
	require.NoError(t, err)
	f.orch.before = func(*types.DeletionRequest) error { f.orch.unlisted = true; return nil }
	_, err = f.uninstall("app", false)
	require.ErrorContains(t, err, "disk error")
	require.NotNil(t, f.volume("shared"))

	f.orch.unlisted, f.orch.before = false, nil
	_, err = f.uninstall("app", false)
	require.NoError(t, err)
	require.Nil(t, f.volume("shared"))
}

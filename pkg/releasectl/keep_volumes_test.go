package releasectl

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unlistable struct{ store.Store }

func (unlistable) List(context.Context, types.ResourceType, string, interface{}) error {
	return errors.New("disk error")
}

// volumeStore can refuse to change volumes, and to store a status of a release.
type volumeStore struct {
	store.Store
	readOnly bool
	broken   string // the volume that can't be written
	onWrite  func() // runs once, before a volume is written
	refuse   types.ReleaseStatus
}

func (s *volumeStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume && (s.readOnly || name == s.broken) {
		return errors.New("disk error")
	}
	if rt == types.ResourceTypeVolume && s.onWrite != nil {
		run := s.onWrite
		s.onWrite = nil
		run()
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, func() error {
		if err := mutate(); err != nil {
			return err
		}
		if rel, ok := target.(*types.Release); ok && s.refuse != "" && rel.Status == s.refuse {
			return errors.New("release write refused")
		}
		return nil
	}, opts...)
}

// keptOrch sees each service delete, and can refuse it. A service it calls failed
// never gets ready.
type keptOrch struct {
	orchestrator.Orchestrator
	before func(*types.DeletionRequest) error
	failed string
	// verifying runs once, when the cast first asks if a service is ready.
	verifying func()
	// unreadable services can't be looked up.
	unreadable bool
	// unlisted: listing services fails.
	unlisted bool
	asked    map[string]bool
}

func (o *keptOrch) ListServices(ctx context.Context, namespace string) ([]*types.Service, error) {
	if o.unlisted {
		return nil, errors.New("disk error")
	}
	return o.Orchestrator.ListServices(ctx, namespace)
}

func (o *keptOrch) GetService(ctx context.Context, namespace, name string) (*types.Service, error) {
	if o.unreadable {
		return nil, errors.New("disk error")
	}
	return o.Orchestrator.GetService(ctx, namespace, name)
}

func (o *keptOrch) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	if o.before != nil {
		if err := o.before(req); err != nil {
			return nil, err
		}
	}
	o.asked[req.Name] = req.KeepVolumes
	return o.Orchestrator.DeleteService(ctx, req)
}

func (o *keptOrch) GetServiceStatus(ctx context.Context, ns, name string) (*types.ServiceStatusInfo, error) {
	st, err := o.Orchestrator.GetServiceStatus(ctx, ns, name)
	if o.verifying != nil {
		o.verifying()
		o.verifying = nil
	}
	if err == nil && name == o.failed {
		st.Status, st.DesiredInstances = types.ServiceStatusFailed, 1
	}
	return st, err
}

type keptFixture struct {
	t    *testing.T
	ctx  context.Context
	c    *Controller
	st   *store.TestStore
	orch *keptOrch
}

func newKeptFixture(t *testing.T) *keptFixture {
	t.Helper()
	c, st := newTestController(t)
	f := &keptFixture{t: t, ctx: context.Background(), c: c, st: st, orch: &keptOrch{Orchestrator: c.orch, asked: map[string]bool{}}}
	c.orch = f.orch
	return f
}

// service has a claimTemplate, "data".
func (f *keptFixture) service(name string, scale int) *types.Service {
	s := validPayload()
	s.Name, s.Scale = name, scale
	s.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/d", ClaimTemplate: &types.VolumeClaimTemplate{
		StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyDelete,
	}}}
	return s
}

func declaredVolume(name string) *types.Volume {
	return &types.Volume{Name: name, Namespace: "default", StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyDelete}
}

func volRef(name string) types.OwnerRef {
	return types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: name}
}

// cast releases services and volumes as name.
func (f *keptFixture) cast(name string, opts func(*release.ReleaseSpec), resources ...any) (*release.Plan, error) {
	f.t.Helper()
	spec := release.ReleaseSpec{Name: name, Namespace: "default", EndKeep: true}
	p := Payloads{Services: map[string]*types.Service{}, Volumes: map[string]*types.Volume{}}
	for _, r := range resources {
		var ref types.OwnerRef
		switch r := r.(type) {
		case *types.Service:
			ref = svcRef("default", r.Name)
			p.Services[ref.Key()] = r
		case *types.Volume:
			ref = volRef(r.Name)
			p.Volumes[ref.Key()] = r
		}
		spec.Resources = append(spec.Resources, release.DesiredResource{Ref: ref})
	}
	if opts != nil {
		opts(&spec)
	}
	_, plan, err := f.c.Cast(f.ctx, spec, p)
	return plan, err
}

// made adds a volume that a service made from its claimTemplate.
func (f *keptFixture) made(name, owner string) {
	f.t.Helper()
	v := declaredVolume(name)
	v.OwnerService = owner
	require.NoError(f.t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", name, v))
}

func (f *keptFixture) uninstall(name string, keep bool) (kept []string, err error) {
	err = f.c.Uninstall(f.ctx, "default", name, UninstallOptions{KeepVolumes: keep, OnKept: func(vols []*types.Volume) {
		for _, v := range vols {
			require.NotNil(f.t, v.Kept)
			kept = append(kept, v.Name)
		}
	}})
	return kept, err
}

// marked lists the names of the marked volumes among names, all of which must exist.
func (f *keptFixture) marked(names ...string) []string {
	f.t.Helper()
	out := []string{}
	for _, name := range names {
		v, err := f.c.volumes.Get(f.ctx, "default", name)
		require.NoError(f.t, err, name)
		if v.Kept != nil {
			require.Equal(f.t, types.ReclaimPolicyRetain, v.ReclaimPolicy)
			out = append(out, name)
		}
	}
	return out
}

func (f *keptFixture) release(name string) *types.Release {
	f.t.Helper()
	rel, err := f.c.releases.GetByName(f.ctx, "default", name)
	require.NoError(f.t, err)
	return rel
}

func notesOf(plan *release.Plan, ref types.OwnerRef) []string {
	for _, ch := range plan.Changes {
		if ch.Ref == ref {
			return ch.Notes
		}
	}
	return nil
}

func TestUninstall_KeepVolumes(t *testing.T) {
	f := newKeptFixture(t)
	resources := func() []any { return []any{f.service("db", 1), f.service("web", 1), declaredVolume("shared")} }
	_, err := f.cast("app", nil, resources()...)
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	f.made("data-db-1", "default/db")
	f.made("data-web-0", "default/web")
	f.made("data-other-0", "default/other")
	ours := []string{"data-db-0", "data-db-1", "data-web-0", "shared"}

	// All are marked before the first delete, so an interrupted one can be
	// repeated without the flag.
	f.orch.before = func(*types.DeletionRequest) error {
		require.Equal(t, ours, f.marked(append(ours, "data-other-0")...))
		return errors.New("interrupted")
	}
	_, err = f.uninstall("app", true)
	require.ErrorContains(t, err, "interrupted")
	f.orch.before = nil
	kept, err := f.uninstall("app", false)
	require.NoError(t, err)
	assert.Equal(t, ours, kept)
	assert.Equal(t, ours, f.marked(append(ours, "data-other-0")...))
	assert.Equal(t, types.ReleaseStatusUninstalled, f.release("app").Status)

	// A deployed cast uses them again, so a later delete deletes them.
	_, err = f.cast("app", nil, resources()...)
	require.NoError(t, err)
	assert.Equal(t, []string{"data-db-1"}, f.marked(ours...), "no replica uses this one")
	kept, err = f.uninstall("app", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"data-db-1"}, kept)
	_, err = f.c.volumes.Get(f.ctx, "default", "shared")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// A replica may make another volume after the others were marked.
func TestUninstall_KeepVolumesAsksTheTeardownToo(t *testing.T) {
	for _, keep := range []bool{false, true} {
		f := newKeptFixture(t)
		_, err := f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		_, err = f.uninstall("app", keep)
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"db": keep}, f.orch.asked)
	}
}

func TestUninstall_KeepVolumesOrNothing(t *testing.T) {
	setup := func(t *testing.T) *keptFixture {
		f := newKeptFixture(t)
		_, err := f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		f.made("data-db-0", "default/db")
		return f
	}
	untouched := func(f *keptFixture) {
		t.Helper()
		require.Equal(t, types.ReleaseStatusDeployed, f.release("app").Status)
		require.Empty(t, f.orch.asked)
	}

	f := setup(t)
	f.c.volumes = repos.NewVolumeRepo(unlistable{f.st})
	_, err := f.uninstall("app", true)
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "this command deleted nothing: list the volumes in default: ")
	untouched(f)

	f = setup(t)
	f.c.volumes = repos.NewVolumeRepo(&volumeStore{Store: f.st, readOnly: true})
	_, err = f.uninstall("app", true)
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "keep volume default/data-db-0: disk error")
	untouched(f)

	f = setup(t)
	f.made("data-db-1", "default/db")
	f.c.volumes = repos.NewVolumeRepo(&volumeStore{Store: f.st, broken: "data-db-1"})
	_, err = f.uninstall("app", true)
	require.ErrorContains(t, err, "deleted nothing: keep volume default/data-db-1 (others are marked as kept now): disk error")
	untouched(f)

	// Whoever may not delete the services marks nothing.
	f = setup(t)
	f.c.SetAdmission(authz.NewGate(castScoped{}))
	err = f.c.Uninstall(authctx.WithSubject(f.ctx, "ci"), "default", "app", UninstallOptions{KeepVolumes: true})
	require.True(t, authz.IsDenied(err), "got %v", err)
	require.Empty(t, f.marked("data-db-0"))
	untouched(f)
}

// The services of a deleted release may still be going, and are only found by
// their stamp.
func TestUninstall_KeepVolumesOfADeletedRelease(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), f.service("taken", 1))
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	f.made("data-taken-0", "default/taken")
	f.orch.Orchestrator.(*orchestrator.FakeOrchestrator).TombstoneOnDelete(true)
	_, err = f.uninstall("app", false)
	require.NoError(t, err)
	require.Empty(t, f.marked("data-db-0"))
	require.NoError(t, f.orch.UpdateServiceFunc(f.ctx, "default", "taken", func(s *types.Service) error {
		s.Metadata.OwnedBy = &types.OwnedBy{Release: "other", Namespace: "default"}
		return nil
	}))

	// Keeping them takes the right to delete the services, as without the flag.
	f.c.SetAdmission(authz.NewGate(castScoped{}))
	err = f.c.Uninstall(authctx.WithSubject(f.ctx, "ci"), "default", "app", UninstallOptions{KeepVolumes: true})
	require.True(t, authz.IsDenied(err), "got %v", err)
	require.NotContains(t, err.Error(), "data-db-0")
	require.Empty(t, f.marked("data-db-0"))
	f.c.SetAdmission(nil)

	_, err = f.uninstall("app", true)
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "deleted already, so --keep-volumes can only keep what is still being deleted, "+
		"and these volumes are, or were kept before: default/data-db-0. ")
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0", "data-taken-0"))

	finishTeardownAfter(f.orch.Orchestrator.(*orchestrator.FakeOrchestrator), "db", 0)
	require.Eventually(t, func() bool { _, err := f.orch.GetService(f.ctx, "default", "db"); return err != nil }, time.Second, time.Millisecond)
	_, err = f.uninstall("app", true)
	require.ErrorContains(t, err, "and nothing of it is. 'rune volume list -A' shows which volumes are left")

	require.NoError(t, f.c.Uninstall(f.ctx, "default", "app", UninstallOptions{KeepVolumes: true, Purge: true}))
	_, err = f.c.releases.GetByName(f.ctx, "default", "app")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// Whatever keeps a cast from being deployed leaves every mark, also on what is
// ready already, and a rollback deletes none of the volumes.
func TestCast_KeepsTheMarksUntilDeployed(t *testing.T) {
	names := []string{"data-db-0", "data-zzz-0", "shared"}
	for name, atomic := range map[string]bool{"not ready": false, "rolled back": true} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			resources := func() []any { return []any{f.service("db", 1), f.service("zzz", 1), declaredVolume("shared")} }
			_, err := f.cast("app", nil, resources()...)
			require.NoError(t, err)
			f.made("data-db-0", "default/db")
			f.made("data-zzz-0", "default/zzz")
			_, err = f.uninstall("app", true)
			require.NoError(t, err)

			f.orch.failed = "zzz"
			_, err = f.cast("app", func(s *release.ReleaseSpec) { s.Atomic = atomic }, resources()...)
			require.ErrorContains(t, err, "zzz entered Failed")
			require.Equal(t, names, f.marked(names...))
			// Deleting what it left doesn't delete them either.
			_, err = f.uninstall("app", false)
			require.NoError(t, err)
			require.Equal(t, names, f.marked(names...))

			f.orch.failed = ""
			_, err = f.cast("app", nil, resources()...)
			require.NoError(t, err)
			require.Empty(t, f.marked(names...))
		})
	}
}

func TestCast_KeepsTheMarksIfDeployedIsNotStored(t *testing.T) {
	f := newKeptFixture(t)
	resources := func() []any { return []any{f.service("db", 1), declaredVolume("shared")} }
	_, err := f.cast("app", nil, resources()...)
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	_, err = f.uninstall("app", true)
	require.NoError(t, err)

	st := &volumeStore{Store: f.st, refuse: types.ReleaseStatusDeployed}
	f.c.releases = repos.NewReleaseRepo(st)
	_, err = f.cast("app", nil, resources()...)
	require.ErrorContains(t, err, "release write refused")
	require.Equal(t, []string{"data-db-0", "shared"}, f.marked("data-db-0", "shared"))

	st.refuse = ""
	_, err = f.cast("app", nil, resources()...)
	require.NoError(t, err)
	require.Empty(t, f.marked("data-db-0", "shared"))
}

func TestCast_EndsTheMarksAfterDetaching(t *testing.T) {
	f := newKeptFixture(t)
	resources := func() []any { return []any{f.service("db", 1), f.service("zzz", 1)} }
	f.made("data-db-0", "default/db") // left by an earlier service
	f.orch.failed = "zzz"
	_, err := f.cast("app", func(s *release.ReleaseSpec) { s.Detach = true }, resources()...)
	require.NoError(t, err)
	status := func(want types.ReleaseStatus) func() bool {
		return func() bool { return f.release("app").Status == want }
	}
	require.Eventually(t, status(types.ReleaseStatusFailed), 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))

	f.orch.failed = ""
	require.Eventually(t, func() bool {
		_, err := f.cast("app", func(s *release.ReleaseSpec) { s.Detach = true }, resources()...)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(f.marked("data-db-0")) == 0 }, 5*time.Second, 10*time.Millisecond)
	require.True(t, status(types.ReleaseStatusDeployed)())
}

// A service gets the volumes that an earlier one of its name left, so a failed
// cast must not take them along.
func TestCast_MarksLeftoverVolumes(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	f.made("data-db-5", "default/db")
	f.made("data-db-1", "default/other")
	f.orch.failed = "db"
	_, err := f.cast("app", func(s *release.ReleaseSpec) { s.Atomic = true }, f.service("db", 2))
	require.Error(t, err)
	require.Equal(t, []string{"data-db-0", "data-db-5"}, f.marked("data-db-0", "data-db-5", "data-db-1"))

	f = newKeptFixture(t)
	f.made("data-db-0", "default/db")
	f.c.volumes = repos.NewVolumeRepo(&volumeStore{Store: f.st, readOnly: true})
	_, err = f.cast("app", nil, f.service("db", 1))
	require.ErrorContains(t, err, "keep volume default/data-db-0")
	_, err = f.orch.GetService(f.ctx, "default", "db")
	require.Error(t, err, "the service may not start before the volume is safe")

	// An update isn't a new service, so its own volumes aren't leftovers.
	f = newKeptFixture(t)
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	f.orch.failed = "db"
	_, err = f.cast("app", nil, f.service("db", 2))
	require.Error(t, err)
	require.Empty(t, f.marked("data-db-0"))
}

// The policy that applies without the mark is the one in the file.
func TestCast_TakesThePolicyFromTheFile(t *testing.T) {
	for _, policy := range []types.ReclaimPolicy{types.ReclaimPolicyRetain, types.ReclaimPolicyDelete, ""} {
		f := newKeptFixture(t)
		_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("shared"))
		require.NoError(t, err)
		f.made("data-db-0", "default/db")
		_, err = f.uninstall("app", true)
		require.NoError(t, err)
		svc, vol := f.service("db", 1), declaredVolume("shared")
		svc.Volumes[0].ClaimTemplate.ReclaimPolicy, vol.ReclaimPolicy = policy, policy
		plan, err := f.cast("app", nil, svc, vol)
		require.NoError(t, err)
		note := "volume data: volumes that were kept get its reclaimPolicy, retain, unless a release declares them"
		if policy == types.ReclaimPolicyDelete {
			require.NotContains(t, notesOf(plan, svcRef("default", "db")), note, "nothing changes")
		} else {
			require.Contains(t, notesOf(plan, svcRef("default", "db")), note)
		}
		for _, name := range []string{"data-db-0", "shared"} {
			v, err := f.c.volumes.Get(f.ctx, "default", name)
			require.NoError(t, err)
			assert.Nil(t, v.Kept)
			want := policy
			if name == "data-db-0" {
				want = cmp.Or(policy, types.ReclaimPolicyRetain)
			}
			assert.Equal(t, want, v.ReclaimPolicy, name)
		}
	}
}

// Only a cast that deploys the volume itself ends its mark, not one that
// merely claims it, but that one names it too.
func TestCast_NamesKeptVolumes(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("shared"), declaredVolume("claimed"))
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	_, err = f.uninstall("app", true)
	require.NoError(t, err)
	since := func(name string) string {
		v, err := f.c.volumes.Get(f.ctx, "default", name)
		require.NoError(t, err)
		return v.Kept.SinceText()
	}
	onShared := "kept on purpose since " + since("shared") + "; this cast uses it, so once it is deployed, its reclaimPolicy applies again"
	onDB := []string{
		"uses kept volumes, with their data; once this is deployed, their reclaimPolicy applies again: default/data-db-0 (1Gi, kept on purpose since " + since("data-db-0") + ", reclaimPolicy delete)",
		"uses volumes that are kept, and stay so: default/claimed (1Gi, kept on purpose since " + since("claimed") + ")",
	}

	web := f.service("db", 1)
	web.Volumes = append(web.Volumes, types.VolumeMount{Name: "c", MountPath: "/c", Claim: &types.VolumeClaim{Name: "claimed"}},
		types.VolumeMount{Name: "s", MountPath: "/s", Claim: &types.VolumeClaim{Name: "shared"}})
	dbRef := svcRef("default", "db")
	spec := release.ReleaseSpec{Name: "another", Namespace: "default", Resources: []release.DesiredResource{{Ref: dbRef}, {Ref: volRef("shared")}},
		Mounts: release.Mounts(map[string]*types.Service{dbRef.Key(): web})}
	plan, err := f.c.Plan(f.ctx, spec)
	require.NoError(t, err)
	require.Equal(t, []string{onShared}, notesOf(plan, volRef("shared")))
	require.Equal(t, onDB, notesOf(plan, dbRef))

	// A volume in a namespace that the caller may not read isn't named.
	other := declaredVolume("secret")
	other.Namespace = "b"
	other.Keep(time.Now())
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "b", "secret", other))
	mounted := spec.Mounts[dbRef.Key()]
	mounted.Claimed = append(mounted.Claimed, types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "b", Name: "secret"})
	spec.Mounts[dbRef.Key()] = mounted
	plan, err = f.c.Plan(f.ctx, spec)
	require.NoError(t, err)
	require.Contains(t, notesOf(plan, dbRef)[1], "b/secret")
	f.c.SetAdmission(authz.NewGate(castScoped{}))
	plan, err = f.c.Plan(authctx.WithSubject(f.ctx, "ci"), spec)
	require.NoError(t, err)
	require.Equal(t, onDB, notesOf(plan, dbRef))
	f.c.SetAdmission(nil)

	plan, err = f.cast("another", func(s *release.ReleaseSpec) { s.Options.Adopt = true }, web, declaredVolume("shared"))
	require.NoError(t, err)
	require.Contains(t, notesOf(plan, volRef("shared")), onShared)
	require.Subset(t, notesOf(plan, dbRef), onDB)
	require.Equal(t, []string{"claimed"}, f.marked("shared", "data-db-0", "claimed"))
}

// A kept volume that the new version no longer declares stays, and the plan says so.
func TestCast_LeavesAKeptVolumeItPrunes(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), declaredVolume("shared"), declaredVolume("plain"))
	require.NoError(t, err)
	v, err := f.c.volumes.Keep(f.ctx, "default", "shared", false)
	require.NoError(t, err)
	note := []string{"kept on purpose since " + v.Kept.SinceText() + ", so it stays"}
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: svcRef("default", "db")}}}
	plan, err := f.c.Plan(f.ctx, spec)
	require.NoError(t, err)
	require.Equal(t, note, notesOf(plan, volRef("shared")))
	require.Empty(t, notesOf(plan, volRef("plain")))
	for _, ch := range plan.Changes {
		require.Empty(t, ch.EndsKeep, "it stays kept")
	}

	plan, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.Equal(t, note, notesOf(plan, volRef("shared")))
	require.Equal(t, []string{"shared"}, f.marked("shared"))
	_, err = f.c.volumes.Get(f.ctx, "default", "plain")
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Equal(t, []types.OwnerRef{svcRef("default", "db")}, f.release("app").Owns)

	// The release doesn't own it any more, but its stamp still says whose it was.
	kept, err := f.uninstall("app", false)
	require.NoError(t, err)
	require.Equal(t, []string{"shared"}, kept)
}

// A service that another release has taken over brought its volumes along.
func TestUninstall_KeepVolumesLeavesThoseOfOthers(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, f.service("db", 1), f.service("web", 1), declaredVolume("shared"))
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	f.made("data-web-0", "default/web")
	_, err = f.cast("new", func(s *release.ReleaseSpec) { s.Options.Adopt = true }, f.service("web", 1), declaredVolume("shared"))
	require.NoError(t, err)
	kept, err := f.uninstall("app", true)
	require.NoError(t, err)
	require.Equal(t, []string{"data-db-0"}, kept)
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0", "data-web-0", "shared"))
}

// The release was taken over once this cast's time was up, e.g. by a delete that
// keeps the volumes again.
func TestEndKeep_OnlyWhileTheCastHoldsTheRelease(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, declaredVolume("shared"))
	require.NoError(t, err)
	_, err = f.c.volumes.Keep(f.ctx, "default", "shared", false)
	require.NoError(t, err)
	a := &applier{c: f.c, op: "old", stamp: types.OwnedBy{Release: "app", Namespace: "default"}}
	plan := &release.Plan{Changes: []release.PlannedChange{{Ref: volRef("shared"), Action: release.ActionUpdate, EndsKeep: []types.OwnerRef{volRef("shared")}}}}
	a.endKeep(f.ctx, plan)
	require.Equal(t, []string{"shared"}, f.marked("shared"))
	a.op = f.release("app").Operation
	a.endKeep(f.ctx, plan)
	require.Empty(t, f.marked("shared"))
}

// A volume that is deleted before it can be marked is no reason to fail.
func TestKeep_SkipsWhatIsGone(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	kept, err := f.c.keep(f.ctx, []*types.Volume{declaredVolume("gone"), declaredVolume("data-db-0")}, false)
	require.NoError(t, err)
	require.Len(t, kept, 1)
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
}

// A cast marks it only for its own safety, also if it fails and is repeated.
func TestCast_LeavesThePolicyOfALeftover(t *testing.T) {
	for _, fails := range []bool{false, true} {
		f := newKeptFixture(t)
		v := declaredVolume("data-db-0")
		v.OwnerService, v.ReclaimPolicy = "default/db", types.ReclaimPolicyRetain
		require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", v.Name, v))
		if fails {
			f.orch.failed = "db"
			_, err := f.cast("app", nil, f.service("db", 1))
			require.Error(t, err)
			require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
			f.orch.failed = ""
		}
		plan, err := f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		if !fails {
			require.Equal(t, []string{"volume data: the claim template change applies only to replicas without a volume yet",
				"volume default/data-db-0 had data from before, so it stays when the volume is deleted: reclaimPolicy retain"}, notesOf(plan, svcRef("default", "db")))
		} else {
			require.NotContains(t, strings.Join(notesOf(plan, svcRef("default", "db")), " "), "had data from before", "the plan has said so")
		}
		require.Empty(t, f.marked("data-db-0"))
		got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
		require.NoError(t, err)
		require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
	}
}

// A rollback takes back that this cast declared the volume, and then it would
// go with the service.
func TestCast_MarksALeftoverThatItDeclares(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	f.orch.failed = "db"
	_, err := f.cast("app", func(s *release.ReleaseSpec) { s.Atomic, s.Options.Adopt = true, true }, f.service("db", 1), declaredVolume("data-db-0"))
	require.Error(t, err)
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
}

// Only the plan is checked against the caller's rights, not the rest of the payload.
func TestCast_EndsNoMarkOutsideThePlan(t *testing.T) {
	f := newKeptFixture(t)
	other := f.service("db", 1)
	other.Namespace = "prod"
	require.NoError(t, f.orch.CreateService(f.ctx, deepCopy(other)))
	var vols []*types.Volume
	for _, name := range []string{"secret", "data-db-0"} {
		v := declaredVolume(name)
		v.Namespace = "prod"
		vols = append(vols, deepCopy(v))
		require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "prod", name, v))
		_, err := f.c.volumes.Keep(f.ctx, "prod", name, false)
		require.NoError(t, err)
	}
	f.c.SetAdmission(authz.NewGate(castScoped{})) // only in default
	_, _, err := f.c.Cast(authctx.WithSubject(f.ctx, "ci"), release.ReleaseSpec{Name: "app", Namespace: "default"}, Payloads{
		Volumes:  map[string]*types.Volume{"volume/prod/secret": vols[0]},
		Services: map[string]*types.Service{"service/prod/db": other},
	})
	require.NoError(t, err)
	for _, v := range vols {
		got, err := f.c.volumes.Get(f.ctx, "prod", v.Name)
		require.NoError(t, err)
		require.NotNil(t, got.Kept, v.Name)
	}
}

// The delete has said that the volumes stay.
func TestEndKeep_LeavesAServiceThatIsBeingDeleted(t *testing.T) {
	f := newKeptFixture(t)
	f.orch.Orchestrator.(*orchestrator.FakeOrchestrator).TombstoneOnDelete(true)
	f.made("data-db-0", "default/db")
	_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
	require.NoError(t, err)
	f.orch.verifying = func() {
		_, err := f.orch.Orchestrator.DeleteService(f.ctx, &types.DeletionRequest{Namespace: "default", Name: "db"})
		require.NoError(t, err)
	}
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
}

// Its storage went with the record, though the pre-image says retain.
func TestCast_DoesNotRestoreAKeptVolumeThatWasDeleted(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("app", nil, declaredVolume("shared"))
	require.NoError(t, err)
	_, err = f.uninstall("app", true)
	require.NoError(t, err)
	f.orch.failed = "db"
	f.orch.verifying = func() { require.NoError(t, f.c.volumes.Delete(f.ctx, "default", "shared")) }
	_, err = f.cast("app", func(s *release.ReleaseSpec) { s.Atomic = true }, f.service("db", 1), declaredVolume("shared"))
	require.ErrorContains(t, err, "its storage is gone")
	_, err = f.c.volumes.Get(f.ctx, "default", "shared")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// The notes are made before the caller's rights are checked.
func TestKeptMounts_GoesByTheVolumesThatExist(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	f.made("data-db-1", "default/db")
	_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-1", false)
	require.NoError(t, err)
	svc := f.service("db", math.MaxInt32)
	mounts := func() map[string]release.Mounted {
		out, err := f.c.keptMounts(f.ctx, map[string]*types.Service{"k": svc, "gone": nil})
		require.NoError(t, err)
		return out
	}
	require.Equal(t, map[string]release.Mounted{"k": {Made: []types.OwnerRef{volRef("data-db-1")}}}, mounts())
	svc.Scale = 1
	require.Equal(t, map[string]release.Mounted{"k": {}}, mounts())
	svc.Volumes = append(svc.Volumes, types.VolumeMount{Name: "x", Claim: &types.VolumeClaim{Name: "shared"}})
	require.Equal(t, map[string]release.Mounted{"k": {Claimed: []types.OwnerRef{volRef("shared")}}}, mounts())
	svc.Scale = 0
	require.Equal(t, map[string]release.Mounted{"k": {Claimed: []types.OwnerRef{volRef("shared")}}}, mounts(), "as the client does")
}

// It is part of that release, which the new service doesn't change.
func TestCast_DoesNotMarkAVolumeOfAnotherRelease(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("vols", func(s *release.ReleaseSpec) { s.Options.Adopt = true }, declaredVolume("data-db-0"))
	require.NoError(t, err)
	f.orch.failed = "db"
	_, err = f.cast("app", nil, f.service("db", 1))
	require.Error(t, err)
	require.Empty(t, f.marked("data-db-0"))

	// Nor is it one of app's to keep, though app's service made it.
	kept, err := f.uninstall("app", true)
	require.NoError(t, err)
	require.Empty(t, kept)
}

// A volume that was declared for a while goes with the service again, unless a
// release still declares it.
func TestCast_GivesAVolumeBackToItsService(t *testing.T) {
	made := func(f *keptFixture) bool {
		t.Helper()
		v, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
		require.NoError(t, err)
		return v.MadeBy("default/db")
	}
	adopt := func(s *release.ReleaseSpec) { s.Options.Adopt = true }
	claiming := func(f *keptFixture) *types.Service {
		s := f.service("db", 1)
		s.Volumes[0].ClaimTemplate, s.Volumes[0].Claim = nil, &types.VolumeClaim{Name: "data-db-0"}
		return s
	}

	for name, first := range map[string]func(f *keptFixture) error{
		"declared, then kept": func(f *keptFixture) error {
			_, err := f.cast("app", adopt, claiming(f), declaredVolume("data-db-0"))
			require.NoError(t, err)
			_, err = f.uninstall("app", true)
			return err
		},
		"kept, then declared by a cast that fails": func(f *keptFixture) error {
			_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
			require.NoError(t, err)
			f.orch.failed = "db"
			_, err = f.cast("app", adopt, claiming(f), declaredVolume("data-db-0"))
			require.Error(t, err)
			f.orch.failed = ""
			return nil
		},
		"declared by a release that is forgotten": func(f *keptFixture) error {
			_, err := f.cast("vols", adopt, declaredVolume("data-db-0"))
			require.NoError(t, err)
			return f.c.Uninstall(f.ctx, "default", "vols", UninstallOptions{KeepVolumes: true, Purge: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			f.made("data-db-0", "default/db")
			require.NoError(t, first(f))
			require.False(t, made(f))
			require.NotEmpty(t, f.marked("data-db-0"))
			_, err := f.cast("app", nil, f.service("db", 1))
			require.NoError(t, err)
			require.Empty(t, f.marked("data-db-0"))
			require.True(t, made(f))
		})
	}

	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.cast("vols", adopt, declaredVolume("data-db-0"))
	require.NoError(t, err)
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.False(t, made(f), "vols still declares it")

	// One that no service made, or that was detached, stays on its own.
	f = newKeptFixture(t)
	v := declaredVolume("data-db-0")
	v.OwnedBy = &types.OwnedBy{Release: "gone", Namespace: "default"}
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", v.Name, v))
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
	require.NoError(t, err)
	require.NotNil(t, got.OwnedBy)
}

// A release that takes the volume at the same moment keeps it.
func TestGiveBack_OnlyWhatItRead(t *testing.T) {
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	v, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
	require.NoError(t, err)
	v.OwnedBy = &types.OwnedBy{Release: "gone", Namespace: "default"}
	var stored types.Volume
	require.NoError(t, f.st.UpdateFunc(f.ctx, types.ResourceTypeVolume, "default", v.Name, &stored, func() error {
		stored.OwnedBy, stored.UpdatedAt = &types.OwnedBy{Release: "new", Namespace: "default"}, time.Now()
		return nil
	}))
	a := &applier{c: f.c}
	_, err = a.giveBack(f.ctx, v, f.service("db", 1))
	require.ErrorContains(t, err, "changed meanwhile")
	got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
	require.NoError(t, err)
	require.Equal(t, "new", got.OwnedBy.Release)
}

// The record of a release that isn't settled doesn't list a volume that it may
// still go back to.
func TestGiveBack_OnlyIfTheReleaseIsDoneWithIt(t *testing.T) {
	other := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "other"}
	for status, back := range map[types.ReleaseStatus]bool{
		types.ReleaseStatusPending: false, types.ReleaseStatusFailed: false, types.ReleaseStatusUninstalling: false,
		types.ReleaseStatusDeployed: true, types.ReleaseStatusUninstalled: true,
	} {
		for _, namespace := range []string{"default", ""} { // an old stamp has none
			for _, listed := range []bool{false, true} {
				f := newKeptFixture(t)
				f.made("data-db-0", "default/db")
				rel := &types.Release{Name: "vols", Namespace: "default", Status: status, Revision: 1, Owns: []types.OwnerRef{other}}
				if listed {
					rel.Owns = append(rel.Owns, volRef("data-db-0"))
				}
				require.NoError(t, f.c.releases.Create(f.ctx, rel))
				require.NoError(t, f.c.releases.Create(f.ctx, &types.Release{Name: "unrelated", Namespace: "default", Status: types.ReleaseStatusPending, Revision: 1}))
				var v types.Volume
				require.NoError(t, f.st.UpdateFunc(f.ctx, types.ResourceTypeVolume, "default", "data-db-0", &v, func() error {
					v.OwnedBy = &types.OwnedBy{Release: "vols", Namespace: namespace}
					return nil
				}))
				goes, err := (&applier{c: f.c}).giveBack(f.ctx, &v, f.service("db", 1))
				require.NoError(t, err)
				require.Equal(t, back && !listed, goes)
				got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
				require.NoError(t, err)
				require.Equal(t, back && !listed, got.MadeBy("default/db"), "%s, stamp in %q, listed: %v", status, namespace, listed)
			}
		}
	}
}

// A leftover that someone then keeps on purpose, or that a cast declares, takes
// the policy from the file like any other.
func TestCast_LeftoverThatSomeoneDecidedOn(t *testing.T) {
	for name, decide := range map[string]func(f *keptFixture) error{
		"kept": func(f *keptFixture) error {
			_, err := f.uninstall("app", true)
			return err
		},
		"declared by a cast that fails": func(f *keptFixture) error {
			_, err := f.cast("app", func(s *release.ReleaseSpec) { s.Options.Adopt = true }, f.service("db", 1), declaredVolume("data-db-0"))
			require.Error(t, err)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			f.made("data-db-0", "default/db")
			svc := func() *types.Service {
				s := f.service("db", 1)
				s.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyRetain
				return s
			}
			f.orch.failed = "db"
			_, err := f.cast("app", nil, svc())
			require.Error(t, err)
			require.NoError(t, decide(f))
			f.orch.failed = ""
			plan, err := f.cast("app", nil, svc())
			require.NoError(t, err)
			require.Contains(t, notesOf(plan, svcRef("default", "db")), "volume data: volumes that were kept get its reclaimPolicy, retain, unless a release declares them")
			got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
			require.NoError(t, err)
			require.Nil(t, got.Kept)
			require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
		})
	}
}

// The service has the volume from its claimTemplate too, with another policy.
func TestCast_TheDeclaredPolicyWins(t *testing.T) {
	for _, volumeFirst := range []bool{false, true} {
		f := newKeptFixture(t)
		f.made("data-db-0", "default/db")
		_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
		require.NoError(t, err)
		declared := declaredVolume("data-db-0")
		declared.ReclaimPolicy = types.ReclaimPolicyRetain
		resources := []any{f.service("db", 1), declared}
		if volumeFirst {
			slices.Reverse(resources)
		}
		_, err = f.cast("app", func(s *release.ReleaseSpec) { s.Options.Adopt = true }, resources...)
		require.NoError(t, err)
		got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
		require.NoError(t, err)
		require.Nil(t, got.Kept)
		require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
	}
}

// A failed cast dropped the volume from the record but didn't prune it. The
// teardown of its service deletes it only once it has no stamp any more.
func TestUninstall_GivesBackAVolumeThatAFailedCastDropped(t *testing.T) {
	adopt := func(s *release.ReleaseSpec) { s.Options.Adopt = true }
	setup := func(t *testing.T) *keptFixture {
		f := newKeptFixture(t)
		f.made("data-db-0", "default/db")
		_, err := f.cast("app", adopt, f.service("db", 1), declaredVolume("data-db-0"))
		require.NoError(t, err)
		f.orch.failed = "db"
		_, err = f.cast("app", nil, f.service("db", 1))
		require.Error(t, err)
		require.NotContains(t, f.release("app").Owns, volRef("data-db-0"))
		f.orch.failed = ""
		return f
	}
	stamp := func(f *keptFixture) *types.OwnedBy {
		v, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
		require.NoError(f.t, err)
		require.Equal(f.t, "default/db", v.OwnerService)
		return v.OwnedBy
	}
	for name, tc := range map[string]struct {
		before func(f *keptFixture)
		back   bool
	}{
		"as it is": {func(*keptFixture) {}, true},
		"the service belongs to another release": {func(f *keptFixture) {
			_, err := f.cast("new", adopt, f.service("db", 1))
			require.NoError(t, err)
		}, false},
		"the service belongs to no release": {func(f *keptFixture) {
			svc, err := f.orch.GetService(f.ctx, "default", "db")
			require.NoError(t, err)
			require.NoError(t, f.orch.UpdateService(f.ctx, deepCopy(svc), func(_, next *types.Service) error {
				next.Metadata.OwnedBy = nil
				return nil
			}))
		}, false},
		"another release declares the volume": {func(f *keptFixture) {
			_, err := f.cast("vols", adopt, declaredVolume("data-db-0"))
			require.NoError(t, err)
		}, false},
		"it may be one of the same name": {func(f *keptFixture) {
			require.NoError(t, f.c.releases.Create(f.ctx, &types.Release{Name: "app", Namespace: "prod", Status: types.ReleaseStatusFailed, Revision: 1}))
			var v types.Volume
			require.NoError(t, f.st.UpdateFunc(f.ctx, types.ResourceTypeVolume, "default", "data-db-0", &v, func() error { v.OwnedBy.Namespace = ""; return nil }))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			tc.before(f)
			before := stamp(f)
			f.orch.before = func(*types.DeletionRequest) error {
				require.Equal(t, tc.back, stamp(f) == nil, "before the service goes")
				return nil
			}
			_, err := f.uninstall("app", false)
			require.NoError(t, err)
			if !tc.back {
				require.Equal(t, before, stamp(f))
			}
		})
	}

	f := setup(t)
	kept, err := f.uninstall("app", true)
	require.NoError(t, err)
	require.Equal(t, []string{"data-db-0"}, kept)

	// One that it still declares is pruned, not given back.
	f = newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err = f.cast("app", adopt, f.service("db", 1), declaredVolume("data-db-0"))
	require.NoError(t, err)
	f.orch.before = func(*types.DeletionRequest) error { require.NotNil(t, stamp(f)); return nil }
	_, err = f.uninstall("app", false)
	require.NoError(t, err)
	_, err = f.c.volumes.Get(f.ctx, "default", "data-db-0")
	require.ErrorIs(t, err, store.ErrNotFound)
}

// A detached volume doesn't go with the service, so the template has no say in
// it, though the service uses it again.
func TestCast_LeavesThePolicyOfADetachedVolume(t *testing.T) {
	f := newKeptFixture(t)
	v := declaredVolume("data-db-0")
	v.ReclaimPolicy = types.ReclaimPolicyRetain
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", v.Name, v))
	_, err := f.c.volumes.Keep(f.ctx, "default", v.Name, false)
	require.NoError(t, err)
	_, err = f.cast("app", nil, f.service("db", 1))
	require.NoError(t, err)
	require.Empty(t, f.marked(v.Name))
	got, err := f.c.volumes.Get(f.ctx, "default", v.Name)
	require.NoError(t, err)
	require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
}

// Deleting the data is nothing that the claimTemplate of another release, which
// only has the name in common, can bring about.
func TestCast_NeverTurnsRetainIntoDelete(t *testing.T) {
	retain := func(f *keptFixture) *types.Service {
		s := f.service("db", 1)
		s.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyRetain
		return s
	}
	for _, keep := range []bool{true, false} { // not kept, the new cast marks it as a leftover
		f := newKeptFixture(t)
		_, err := f.cast("r", nil, retain(f))
		require.NoError(t, err)
		v := declaredVolume("data-db-0")
		v.OwnerService, v.ReclaimPolicy = "default/db", types.ReclaimPolicyRetain
		require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "default", v.Name, v))
		_, err = f.uninstall("r", keep)
		require.NoError(t, err)
		plan, err := f.cast("other", nil, f.service("db", 1))
		require.NoError(t, err)
		if keep {
			require.Contains(t, notesOf(plan, svcRef("default", "db")), "volume data: volumes that were kept with reclaimPolicy retain stay that way, though the claimTemplate says delete")
		}
		got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
		require.NoError(t, err)
		require.Nil(t, got.Kept)
		require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
	}
}

type volumeRights struct{ verbs []string }

func (r volumeRights) Authorize(_ context.Context, _, resource, verb, _ string) (bool, error) {
	return resource != "volumes" || slices.Contains(r.verbs, verb), nil
}

// Taking a volume into use that someone chose to keep is a change to it.
func TestPlan_NamesTheVolumesItStopsKeeping(t *testing.T) {
	f := newKeptFixture(t)
	for _, name := range []string{"data-db-1", "data-db-0", "data-db-2", "data-db-3", "data-db-4"} {
		f.made(name, "default/db")
	}
	_, err := f.cast("vols", nil, declaredVolume("shared"), declaredVolume("claimed"))
	require.NoError(t, err)
	for _, name := range []string{"data-db-0", "data-db-1", "data-db-4", "shared", "claimed"} {
		_, err := f.c.volumes.Keep(f.ctx, "default", name, false)
		require.NoError(t, err)
	}
	_, err = f.c.volumes.Keep(f.ctx, "default", "data-db-2", true)
	require.NoError(t, err)

	db := f.service("db", 4)
	db.Volumes = append(db.Volumes, types.VolumeMount{Name: "c", MountPath: "/c", Claim: &types.VolumeClaim{Name: "claimed"}})
	dbRef := svcRef("default", "db")
	payload := func() Payloads {
		return Payloads{Services: map[string]*types.Service{dbRef.Key(): deepCopy(db)}, Volumes: map[string]*types.Volume{volRef("shared").Key(): declaredVolume("shared")}}
	}
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Options: release.Options{Adopt: true},
		Resources: []release.DesiredResource{{Ref: dbRef}, {Ref: volRef("shared")}}, Mounts: release.Mounts(payload().Services)}
	slices.Reverse(spec.Mounts[dbRef.Key()].Made) // the order says nothing
	ci := authctx.WithSubject(f.ctx, "ci")
	ends := func(p *release.Plan) map[types.OwnerRef][]types.OwnerRef {
		out := map[types.OwnerRef][]types.OwnerRef{}
		for _, ch := range p.Changes {
			out[ch.Ref] = ch.EndsKeep
		}
		return out
	}
	want := map[types.OwnerRef][]types.OwnerRef{dbRef: {volRef("data-db-0"), volRef("data-db-1")}, volRef("shared"): {volRef("shared")}}

	f.c.SetAdmission(authz.NewGate(volumeRights{}))
	_, err = f.c.Plan(ci, spec)
	require.True(t, authz.IsDenied(err), "%v", err)
	f.c.SetAdmission(authz.NewGate(volumeRights{verbs: []string{"get"}}))
	plan, err := f.c.Plan(ci, spec)
	require.NoError(t, err)
	require.Equal(t, want, ends(plan))

	onlyDB := spec
	onlyDB.Resources = spec.Resources[:1]
	f.c.SetAdmission(authz.NewGate(volumeRights{verbs: []string{"get"}}))
	for _, detach := range []bool{false, true} {
		onlyDB.Detach = detach
		_, _, err = f.c.Cast(ci, onlyDB, Payloads{Services: payload().Services})
		require.True(t, authz.IsDenied(err), "%v", err)
		require.ErrorContains(t, err, "this cast uses volumes that are kept")
	}
	_, err = f.c.releases.GetByName(f.ctx, "default", "app")
	require.ErrorIs(t, err, store.ErrNotFound)

	// A caller who was shown a plan without them hasn't agreed to it.
	f.c.SetAdmission(authz.NewGate(volumeRights{verbs: []string{"get", "update"}}))
	shown := *plan
	shown.Changes = slices.Clone(plan.Changes)
	shown.Changes[0].EndsKeep = nil
	spec.Expected = &shown
	_, _, err = f.c.Cast(ci, spec, payload())
	require.ErrorIs(t, err, release.ErrEndsKeep)
	require.ErrorContains(t, err, "default/data-db-0")
	shown.Changes[0].EndsKeep = append(slices.Clone(plan.Changes[0].EndsKeep), volRef("data-db-4"))
	_, _, err = f.c.Cast(ci, spec, payload())
	require.ErrorIs(t, err, release.ErrEndsKeep)
	all := []string{"data-db-0", "data-db-1", "data-db-2", "data-db-4", "shared", "claimed"}
	require.Equal(t, all, f.marked(all...))

	// Nobody has agreed to one that is kept only now, either.
	spec.Expected = plan
	f.orch.verifying = func() {
		_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-3", false)
		require.NoError(t, err)
	}
	_, got, err := f.c.Cast(ci, spec, payload())
	require.NoError(t, err)
	require.Equal(t, want, ends(got))
	require.Equal(t, []string{"data-db-4", "claimed", "data-db-3"}, f.marked(append(all, "data-db-3")...))
}

// Otherwise the refusal would tell a caller without the rights which secrets the
// release has, and that the key is unusable.
func TestCast_ChecksTheRightToEndKeepingBeforeTheKey(t *testing.T) {
	f := newKeptFixture(t)
	c, st, gate := newGatedController(t)
	f.c, f.st = c, st.(*store.TestStore)
	creds := secretRef("default", "creds")
	_, _, err := c.Cast(f.ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: creds}}},
		Payloads{Secrets: map[string]*types.Secret{creds.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}}})
	require.NoError(t, err)
	f.made("data-db-0", "default/db")
	_, err = c.volumes.Keep(f.ctx, "default", "data-db-0", false)
	require.NoError(t, err)
	gate.Set(false, "the secret master key is missing")
	f.ctx = authctx.WithSubject(f.ctx, "ci")

	// This cast ends the mark, and deletes the secret.
	c.SetAdmission(authz.NewGate(volumeRights{verbs: []string{"get"}}))
	_, err = f.cast("app", nil, f.service("db", 1))
	require.True(t, authz.IsDenied(err), "%v", err)
	require.ErrorContains(t, err, "this cast uses volumes that are kept")

	c.SetAdmission(authz.NewGate(volumeRights{verbs: []string{"get", "update"}}))
	_, err = f.cast("app", nil, f.service("db", 1))
	require.ErrorContains(t, err, "master key is unusable")
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
}

// An older CLI sends no plan and doesn't ask, and a mark can be set after a plan
// was shown.
func TestCast_NeedsConsentToStopKeeping(t *testing.T) {
	for _, detach := range []bool{false, true} {
		f := newKeptFixture(t)
		opts := func(agree bool) func(*release.ReleaseSpec) {
			return func(s *release.ReleaseSpec) { s.EndKeep, s.Detach = agree, detach }
		}
		f.made("data-db-0", "default/db")
		_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
		require.NoError(t, err)
		_, err = f.cast("app", opts(false), f.service("db", 1))
		require.ErrorIs(t, err, release.ErrEndsKeep)
		require.ErrorContains(t, err, "default/data-db-0")
		require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
		_, err = f.c.releases.GetByName(f.ctx, "default", "app")
		require.ErrorIs(t, err, store.ErrNotFound)

		_, err = f.cast("app", opts(true), f.service("db", 1))
		require.NoError(t, err)
		require.Eventually(t, func() bool { return len(f.marked("data-db-0")) == 0 }, 5*time.Second, 10*time.Millisecond)
	}

	// Nobody chose to keep these.
	f := newKeptFixture(t)
	f.made("data-db-0", "default/db")
	_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", true)
	require.NoError(t, err)
	_, err = f.cast("app", func(s *release.ReleaseSpec) { s.EndKeep = false }, f.service("db", 1))
	require.NoError(t, err)
	require.Empty(t, f.marked("data-db-0"))
}

// The volume controller marks a volume that finds old storage only during the
// cast, so no plan could say what happens to that data.
func TestCast_SaysThatAVolumeHadData(t *testing.T) {
	f := newKeptFixture(t)
	f.orch.verifying = func() {
		f.made("data-db-0", "default/db")
		for _, name := range []string{"shared", "data-db-0"} {
			_, err := f.c.volumes.Keep(f.ctx, "default", name, true)
			require.NoError(t, err)
		}
	}
	plan, err := f.cast("app", nil, f.service("db", 1), declaredVolume("shared"), declaredVolume("new"))
	require.NoError(t, err)
	require.Contains(t, notesOf(plan, volRef("shared")), "volume default/shared had data from before; its reclaimPolicy, delete, applies to that too from now on")
	require.Contains(t, notesOf(plan, svcRef("default", "db")), "volume default/data-db-0 had data from before; its reclaimPolicy, delete, applies to that too from now on")
	require.Empty(t, notesOf(plan, volRef("new")))

	// Here the file says itself that the data stays.
	f = newKeptFixture(t)
	db := f.service("db", 1)
	db.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyRetain
	f.made("data-db-0", "default/db")
	plan, err = f.cast("app", nil, db)
	require.NoError(t, err)
	require.NotContains(t, strings.Join(notesOf(plan, svcRef("default", "db")), " "), "had data from before")
}

// Its file says delete at every cast, and would delete data that nobody has
// decided on.
func TestCast_KeepsStorageThatADeclaredVolumeFound(t *testing.T) {
	f := newKeptFixture(t)
	noAgreement := func(s *release.ReleaseSpec) { s.EndKeep, s.Options.Adopt = false, true }
	const stays = "had data from before, so it stays, though its reclaimPolicy is delete"
	f.orch.verifying = func() {
		var v types.Volume
		require.NoError(t, f.st.UpdateFunc(f.ctx, types.ResourceTypeVolume, "default", "shared", &v, func() error {
			v.Keep(time.Now())
			v.Kept.Leftover, v.Kept.Found = true, true
			return nil
		}))
	}
	cast := func(policy types.ReclaimPolicy) string {
		v := declaredVolume("shared")
		v.ReclaimPolicy = policy
		plan, err := f.cast("app", noAgreement, f.service("db", 1), v)
		require.NoError(t, err)
		require.Empty(t, plan.Changes[1].EndsKeep)
		return strings.Join(notesOf(plan, volRef("shared")), "; ")
	}
	require.Contains(t, cast(types.ReclaimPolicyDelete), stays)
	for range 2 {
		notes := cast(types.ReclaimPolicyDelete)
		require.Contains(t, notes, "as it has data from before, so it stays, though")
		require.NotContains(t, notes, stays, "the plan has said so")
		require.Equal(t, []string{"shared"}, f.marked("shared"))
	}
	kept, err := f.uninstall("app", false)
	require.NoError(t, err)
	require.Equal(t, []string{"shared"}, kept)
	require.Contains(t, cast(types.ReclaimPolicyDelete), "so it stays, though")

	cast(types.ReclaimPolicyRetain)
	got, err := f.c.volumes.Get(f.ctx, "default", "shared")
	require.NoError(t, err)
	require.Nil(t, got.Kept)
	require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
}

// Another release's file decides on a volume that it declares.
func TestCast_LeavesThePolicyOfAnotherReleasesVolume(t *testing.T) {
	f := newKeptFixture(t)
	_, err := f.cast("vols", nil, declaredVolume("data-db-0"))
	require.NoError(t, err)
	_, err = f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
	require.NoError(t, err)
	db := f.service("db", 1)
	db.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyRetain
	_, err = f.cast("app", nil, db)
	require.NoError(t, err)
	got, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
	require.NoError(t, err)
	require.Nil(t, got.Kept)
	require.Equal(t, types.ReclaimPolicyDelete, got.ReclaimPolicy)
}

// The mounts come from the client, and may not be used to ask about volumes that
// the service can't have made.
func TestPlan_IgnoresMadeVolumesElsewhere(t *testing.T) {
	f := newKeptFixture(t)
	v := declaredVolume("data-db-0")
	v.Namespace = "prod"
	v.Keep(time.Now())
	require.NoError(t, f.st.Create(f.ctx, types.ResourceTypeVolume, "prod", v.Name, v))
	f.c.SetAdmission(authz.NewGate(castScoped{})) // only in default
	db := svcRef("default", "db")
	plan, err := f.c.Plan(authctx.WithSubject(f.ctx, "ci"), release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: db}}, Mounts: map[string]release.Mounted{db.Key(): {Made: []types.OwnerRef{refOf(v)}}}})
	require.NoError(t, err)
	require.Empty(t, plan.Changes[0].EndsKeep)
	require.Empty(t, plan.Changes[0].Notes)
}

// Who may not read volumes gets the same plan, whether one is kept or not. The
// cast asks for the right to end the mark.
func TestPlan_SaysNothingAboutVolumesThatMayNotBeRead(t *testing.T) {
	plan := func(kept bool) (*release.Plan, *keptFixture) {
		f := newKeptFixture(t)
		f.made("data-db-0", "default/db")
		if kept {
			_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
			require.NoError(t, err)
		}
		f.c.SetAdmission(authz.NewGate(volumeRights{}))
		f.ctx = authctx.WithSubject(f.ctx, "ci")
		db := svcRef("default", "db")
		p, err := f.c.Plan(f.ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: db}},
			Mounts: map[string]release.Mounted{db.Key(): {Made: []types.OwnerRef{volRef("data-db-0"), volRef("data-db-9")}}}})
		require.NoError(t, err)
		return p, f
	}
	without, _ := plan(false)
	with, f := plan(true)
	require.Equal(t, without, with)

	_, err := f.cast("app", nil, f.service("db", 1))
	require.True(t, authz.IsDenied(err), "%v", err)
	require.ErrorContains(t, err, "this cast uses volumes that are kept")
	require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
}

// Without knowing whether the service is being deleted, the volumes stay kept.
func TestEndKeep_MarksAgainIfTheServiceCannotBeRead(t *testing.T) {
	for _, gone := range []bool{false, true} {
		f := newKeptFixture(t)
		f.made("data-db-0", "default/db")
		_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
		require.NoError(t, err)
		st := &volumeStore{Store: f.st}
		f.c.volumes = repos.NewVolumeRepo(st)
		f.orch.verifying = func() {
			st.onWrite = func() {
				f.orch.unreadable = !gone
				if gone {
					_, err := f.orch.Orchestrator.DeleteService(f.ctx, &types.DeletionRequest{Namespace: "default", Name: "db"})
					require.NoError(t, err)
				}
			}
		}
		_, err = f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		require.Nil(t, st.onWrite)
		require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
	}
}

// A service's delete that starts while the marks end has said that the volumes stay.
func TestEndKeep_MarksAgainIfTheServiceIsDeletedMeanwhile(t *testing.T) {
	for _, leftover := range []bool{false, true} {
		f := newKeptFixture(t)
		fake := f.orch.Orchestrator.(*orchestrator.FakeOrchestrator)
		fake.TombstoneOnDelete(true)
		f.made("data-db-0", "default/db")
		if !leftover {
			_, err := f.c.volumes.Keep(f.ctx, "default", "data-db-0", false)
			require.NoError(t, err)
		}
		st := &volumeStore{Store: f.st}
		f.c.volumes = repos.NewVolumeRepo(st)
		f.orch.verifying = func() {
			st.onWrite = func() {
				_, err := fake.DeleteService(f.ctx, &types.DeletionRequest{Namespace: "default", Name: "db"})
				require.NoError(t, err)
			}
		}
		_, err := f.cast("app", nil, f.service("db", 1))
		require.NoError(t, err)
		require.Nil(t, st.onWrite)
		require.Equal(t, []string{"data-db-0"}, f.marked("data-db-0"))
		v, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
		require.NoError(t, err)
		require.Equal(t, leftover, v.Kept.Leftover)
		require.Equal(t, types.ReclaimPolicyDelete, v.Kept.ReclaimPolicy)
	}
}

// The release declared the volume with delete for a while. The claimTemplate that
// it goes back to says retain.
func TestGiveBack_TakesRetainFromTheTemplate(t *testing.T) {
	for name, finish := range map[string]func(f *keptFixture, svc func(int) *types.Service) error{
		"next cast": func(f *keptFixture, svc func(int) *types.Service) error {
			_, err := f.cast("app", nil, svc(1))
			return err
		},
		"the release goes": func(f *keptFixture, _ func(int) *types.Service) error {
			_, err := f.uninstall("app", false)
			return err
		},
		"scaled down since": func(f *keptFixture, svc func(int) *types.Service) error {
			if _, err := f.cast("app", nil, svc(0)); err != nil {
				return err
			}
			_, err := f.uninstall("app", false)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeptFixture(t)
			svc := func(scale int) *types.Service {
				s := f.service("db", scale)
				s.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyRetain
				return s
			}
			f.made("data-db-0", "default/db")
			_, err := f.cast("app", func(s *release.ReleaseSpec) { s.Options.Adopt = true }, svc(1), declaredVolume("data-db-0"))
			require.NoError(t, err)
			f.orch.failed = "db"
			_, err = f.cast("app", nil, svc(1)) // drops it from the record
			require.Error(t, err)
			f.orch.failed = ""
			require.NoError(t, finish(f, svc))
			v, err := f.c.volumes.Get(f.ctx, "default", "data-db-0")
			require.NoError(t, err)
			require.Nil(t, v.OwnedBy)
			require.Equal(t, types.ReclaimPolicyRetain, v.ReclaimPolicy)
		})
	}
}

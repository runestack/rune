package releasectl

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteRecorder sees each service delete, and can refuse it.
type deleteRecorder struct {
	orchestrator.Orchestrator
	before func(*types.DeletionRequest) error
	kept   map[string]bool
	// late is the service whose teardown had already started, with lateSteps left.
	late      string
	lateSteps []types.FinalizerType
}

func (d *deleteRecorder) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	if d.before != nil {
		if err := d.before(req); err != nil {
			return nil, err
		}
	}
	d.kept[req.Name] = req.KeepVolumes
	if _, err := d.GetService(ctx, req.Namespace, req.Name); err != nil {
		return nil, orchestrator.ErrServiceNotFound // which the fake doesn't report
	}
	resp, err := d.Orchestrator.DeleteService(ctx, req)
	if resp != nil && req.Name == d.late {
		resp.AlreadyDeleting, resp.VolumesAtRisk, resp.Finalizers = true, true, nil
		for _, step := range d.lateSteps {
			resp.Finalizers = append(resp.Finalizers, types.Finalizer{Type: step})
		}
	}
	return resp, err
}

// The flag comes when volumes may already have been deleted. The answer must
// not call those kept, also not after an interruption.
func TestUninstall_KeepVolumesTooLate(t *testing.T) {
	ctx := context.Background()
	own := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "shared"}
	db, web := svcRef("default", "db"), svcRef("default", "web")
	volume := func(name, owner string) *types.Volume {
		return &types.Volume{Name: name, Namespace: "default", OwnerService: owner, StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO}
	}
	setup := func(t *testing.T) (*Controller, *deleteRecorder, func(UninstallOptions) (KeptVolumes, error)) {
		c, st := newTestController(t)
		orch := &deleteRecorder{Orchestrator: c.orch, kept: map[string]bool{}}
		c.orch = orch
		p := validPayload()
		p.Name = "db"
		_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: db}, {Ref: web}, {Ref: own}}},
			Payloads{Services: map[string]*types.Service{db.Key(): p, web.Key(): validPayload()}, Volumes: map[string]*types.Volume{own.Key(): volume("shared", "")}})
		require.NoError(t, err)
		for name, owner := range map[string]string{"data-db-0": "default/db", "data-web-0": "default/web"} {
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", name, volume(name, owner)))
		}
		return c, orch, func(o UninstallOptions) (got KeptVolumes, err error) {
			o.OnKept = func(k KeptVolumes) { got = k }
			return got, c.Uninstall(ctx, "default", "app", o)
		}
	}
	names := func(k KeptVolumes) (out []string) {
		for _, v := range k.Volumes {
			out = append(out, v.Name)
		}
		return out
	}
	refuse := func(service string) func(*types.DeletionRequest) error {
		return func(req *types.DeletionRequest) error {
			if req.Name == service {
				return errors.New("interrupted")
			}
			return nil
		}
	}

	t.Run("a service is being deleted", func(t *testing.T) {
		for _, steps := range [][]types.FinalizerType{{types.FinalizerTypeVolumeRelease}, nil} {
			_, orch, uninstall := setup(t)
			orch.late, orch.lateSteps = "db", steps
			got, err := uninstall(UninstallOptions{KeepVolumes: true})
			require.NoError(t, err)
			assert.Equal(t, []types.OwnerRef{db}, got.AtRisk)
			assert.ElementsMatch(t, []string{"data-web-0", "shared"}, names(got))
			assert.False(t, got.TooLate)
		}
	})

	t.Run("an earlier delete without the flag got halfway", func(t *testing.T) {
		c, orch, uninstall := setup(t)
		orch.before = refuse("web")
		for range 2 {
			_, err := uninstall(UninstallOptions{})
			require.ErrorContains(t, err, "interrupted")
		}
		require.NoError(t, c.volumes.Delete(ctx, "default", "shared"))

		// This one is interrupted too, after it found db gone.
		_, err := uninstall(UninstallOptions{KeepVolumes: true})
		require.ErrorContains(t, err, "interrupted")
		orch.before = nil
		got, err := uninstall(UninstallOptions{})
		require.NoError(t, err)
		assert.Equal(t, []types.OwnerRef{db}, got.AtRisk)
		assert.Equal(t, []types.OwnerRef{own}, got.Missing)
		assert.Equal(t, []string{"data-web-0"}, names(got))
	})

	t.Run("the release was already deleted", func(t *testing.T) {
		for _, kept := range []bool{false, true} {
			_, _, uninstall := setup(t)
			_, err := uninstall(UninstallOptions{KeepVolumes: kept})
			require.NoError(t, err)
			got, err := uninstall(UninstallOptions{KeepVolumes: true})
			require.NoError(t, err)
			assert.Equal(t, KeptVolumes{TooLate: !kept}, got)
		}
	})

	for name, tc := range map[string]struct {
		steps []types.FinalizerType
		want  []types.OwnerRef
	}{
		"a retry finds a service without a volume step": {nil, nil},
		"a retry finds a service deleting its volumes":  {[]types.FinalizerType{types.FinalizerTypeVolumeRelease}, []types.OwnerRef{db}},
	} {
		t.Run(name, func(t *testing.T) {
			_, orch, uninstall := setup(t)
			orch.before = refuse("db")
			_, err := uninstall(UninstallOptions{KeepVolumes: true})
			require.ErrorContains(t, err, "interrupted")
			orch.before, orch.late, orch.lateSteps = nil, "db", tc.steps
			got, err := uninstall(UninstallOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.AtRisk)
		})
	}
}

func TestUninstall_KeepVolumes(t *testing.T) {
	c, st := newTestController(t)
	ctx := context.Background()
	orch := &deleteRecorder{Orchestrator: c.orch, kept: map[string]bool{}}
	c.orch = orch

	own := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "shared"}
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{
		{Ref: svcRef("default", "db")}, {Ref: svcRef("default", "web")}, {Ref: own},
	}}
	cast := func() {
		t.Helper()
		db, web := validPayload(), validPayload()
		db.Name = "db"
		_, _, err := c.Cast(ctx, spec, Payloads{
			Services: map[string]*types.Service{svcRef("default", "db").Key(): db, svcRef("default", "web").Key(): web},
			Volumes:  map[string]*types.Volume{own.Key(): {Name: "shared", Namespace: "default", StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyDelete}},
		})
		require.NoError(t, err)
	}
	cast()
	for name, owner := range map[string]string{"data-db-0": "default/db", "data-db-1": "default/db", "data-other-0": "default/other", "data-x-0": "other/db"} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", name,
			&types.Volume{Name: name, Namespace: "default", OwnerService: owner, ReclaimPolicy: types.ReclaimPolicyDelete}))
	}
	var kept []string
	onKept := func(k KeptVolumes) {
		require.False(t, k.TooLate)
		require.Empty(t, k.AtRisk)
		require.Empty(t, k.Missing)
		for _, v := range k.Volumes {
			kept = append(kept, v.Name)
		}
	}

	// The decision is stored before the first delete, so the second run keeps
	// the volumes without being asked to.
	calls := 0
	orch.before = func(*types.DeletionRequest) error {
		rel, err := c.releases.GetByName(ctx, "default", "app")
		require.NoError(t, err)
		require.True(t, rel.KeepVolumes)
		require.Equal(t, types.ReleaseStatusUninstalling, rel.Status)
		if calls++; calls == 2 {
			return errors.New("interrupted")
		}
		return nil
	}
	require.ErrorContains(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true, OnKept: onKept}), "interrupted")
	assert.Empty(t, kept)
	orch.before = nil
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{OnKept: onKept}))
	assert.Equal(t, map[string]bool{"db": true, "web": true}, orch.kept)
	assert.ElementsMatch(t, []string{"shared", "data-db-0", "data-db-1"}, kept)
	require.NoError(t, st.Get(ctx, types.ResourceTypeVolume, "default", "shared", &types.Volume{}))

	// It was only for that uninstall.
	cast()
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{OnKept: func(KeptVolumes) { t.Fatal("nothing is kept") }}))
	assert.Equal(t, map[string]bool{"db": false, "web": false}, orch.kept)
	require.Error(t, st.Get(ctx, types.ResourceTypeVolume, "default", "shared", &types.Volume{}))
}

// A cast that is rolled back removes the service it created, but not the
// volumes an earlier service of that name had left.
func TestCast_RollbackKeepsVolumesItFound(t *testing.T) {
	ctx := context.Background()
	for owner, want := range map[string]bool{"default/web": true, "default/other": false, "other/web": false} {
		t.Run(owner, func(t *testing.T) {
			c, st := newTestController(t)
			orch := &deleteRecorder{Orchestrator: c.orch, kept: map[string]bool{}}
			c.orch = orch
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-web-0",
				&types.Volume{Name: "data-web-0", Namespace: "default", OwnerService: owner}))
			web, bad := svcRef("default", "web"), svcRef("default", "zzz")
			_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Atomic: true, Resources: []release.DesiredResource{{Ref: web}, {Ref: bad}}},
				Payloads{Services: map[string]*types.Service{web.Key(): validPayload()}}) // zzz has no payload
			require.Error(t, err)
			assert.Equal(t, map[string]bool{"web": want}, orch.kept)
		})
	}
}

type unlistable struct{ store.Store }

func (unlistable) List(context.Context, types.ResourceType, string, interface{}) error {
	return errors.New("disk error")
}

func TestKeptVolumes_CannotList(t *testing.T) {
	c, st := newTestController(t)
	c.volumes = repos.NewVolumeRepo(unlistable{st})
	ref := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "shared"}
	assert.Equal(t, KeptVolumes{Unknown: []string{"default"}}, c.keptVolumes(context.Background(), []types.OwnerRef{ref}, nil))
}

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

// deleteRecorder sees each service delete, and can refuse it.
type deleteRecorder struct {
	orchestrator.Orchestrator
	before func(*types.DeletionRequest) error
	kept   map[string]bool
	late   string // the service whose teardown had already started
}

func (d *deleteRecorder) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	if d.before != nil {
		if err := d.before(req); err != nil {
			return nil, err
		}
	}
	d.kept[req.Name] = req.KeepVolumes
	resp, err := d.Orchestrator.DeleteService(ctx, req)
	if resp != nil && req.Name == d.late {
		resp.AlreadyDeleting, resp.VolumesAtRisk = true, true
	}
	return resp, err
}

func TestUninstall_KeepVolumesTooLate(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	c.orch = &deleteRecorder{Orchestrator: c.orch, kept: map[string]bool{}, late: "db"}
	db := validPayload()
	db.Name = "db"
	_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: svcRef("default", "db")}, {Ref: svcRef("default", "web")}}},
		Payloads{Services: map[string]*types.Service{svcRef("default", "db").Key(): db, svcRef("default", "web").Key(): validPayload()}})
	require.NoError(t, err)
	var got KeptVolumes
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true, OnKept: func(k KeptVolumes) { got = k }}))
	assert.Equal(t, KeptVolumes{AtRisk: []types.OwnerRef{svcRef("default", "db")}}, got)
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
		require.Empty(t, k.AtRisk)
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

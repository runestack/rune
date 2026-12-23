package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A cast's volumes get the driver checks a direct CreateVolume gets. They
// reach the controller only through this wiring, and nothing else fails
// when it is dropped.
func TestReleaseService_CastChecksVolumesAgainstTheDriver(t *testing.T) {
	ctx := context.Background()
	logger := log.NewTestLogger()
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	// The local driver supports ReadWriteOnce only.
	require.NoError(t, repos.NewStorageClassRepo(st).Create(ctx, &types.StorageClass{Name: "local", Driver: "local"}))
	rs := newReleaseService(orchestrator.NewFakeOrchestrator(), st, service.NewVolumeService(st, logger), nil, false, logger)

	raw, err := json.Marshal(&types.Volume{Name: "data", Namespace: "default", StorageClassName: "local",
		Size: "1Gi", AccessMode: types.AccessModeRWX})
	require.NoError(t, err)
	_, err = rs.Cast(ctx, &generated.CastRequest{Spec: &generated.ReleaseSpec{
		Name: "app", Namespace: "default",
		Resources: []*generated.OwnerRef{{ResourceType: "volume", Namespace: "default", Name: "data"}},
		Payloads:  &generated.RenderedPayloads{Volumes: map[string]string{"volume/default/data": string(raw)}},
	}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "got %v", err)
	assert.Contains(t, status.Convert(err).Message(), "accessMode")
}

// failedConfigmapDelete fails every configmap delete.
type failedConfigmapDelete struct{ store.Store }

func (s failedConfigmapDelete) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target any, check func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeConfigmap {
		return errors.New("disk full")
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

// With storage.preserveOnDelete a rollback may bring back a service whose
// local volumes say reclaimPolicy: delete. The controller learns of the
// setting only through this wiring.
func TestReleaseService_RollbackKnowsLocalVolumesArePreserved(t *testing.T) {
	for _, preserve := range []bool{true, false} {
		ctx := context.Background()
		logger := log.NewTestLogger()
		st := failedConfigmapDelete{store.NewTestStoreWithOptions(store.StoreOptions{
			ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
		})}
		require.NoError(t, repos.NewStorageClassRepo(st).Create(ctx, &types.StorageClass{Name: "local", Driver: "local"}))
		require.NoError(t, repos.NewVolumeRepo(st).Create(ctx, &types.Volume{Name: "data-db-0", Namespace: "default", StorageClassName: "local",
			Size: "1Gi", ReclaimPolicy: types.ReclaimPolicyDelete, OwnerService: "default/db", Handle: "/vols/db"}))
		orch := orchestrator.NewFakeOrchestrator()
		rs := newReleaseService(orch, st, service.NewVolumeService(st, logger), nil, preserve, logger)

		db, err := json.Marshal(&types.Service{Name: "db", Namespace: "default", Image: "pg:1", Scale: 1, Volumes: []types.VolumeMount{{
			Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyDelete}}}})
		require.NoError(t, err)
		spec := &generated.ReleaseSpec{Name: "app", Namespace: "default", Atomic: true,
			Resources: []*generated.OwnerRef{
				{ResourceType: "service", Namespace: "default", Name: "db"},
				{ResourceType: "configmap", Namespace: "default", Name: "cfg"}},
			Payloads: &generated.RenderedPayloads{
				Services:   map[string]string{"service/default/db": string(db)},
				Configmaps: map[string]string{"configmap/default/cfg": `{"name":"cfg","namespace":"default","data":{"k":"v"}}`}}}
		_, err = rs.Cast(ctx, &generated.CastRequest{Spec: spec})
		require.NoError(t, err)

		// Prunes the service, then fails on the configmap and rolls back.
		_, err = rs.Cast(ctx, &generated.CastRequest{Spec: &generated.ReleaseSpec{Name: "app", Namespace: "default", Atomic: true}})
		require.ErrorContains(t, err, "disk full")
		_, err = orch.GetService(ctx, "default", "db")
		assert.Equal(t, preserve, err == nil, "preserve=%v: %v", preserve, err)
	}
}

func TestOptions_PreservesLocalVolumes(t *testing.T) {
	for runefile, want := range map[string]bool{
		"": false,
		"[storage.drivers.local]\npreserveOnDelete = true\n":  true,
		"[storage.drivers.local]\npreserveOnDelete = false\n": false,
		"[storage.drivers.other]\npreserveOnDelete = true\n":  false,
	} {
		path := filepath.Join(t.TempDir(), "runefile.toml")
		require.NoError(t, os.WriteFile(path, []byte(runefile), 0o600))
		cfg, err := config.Load(path)
		require.NoError(t, err)
		assert.Equal(t, want, (&Options{StorageDriverConfigs: cfg.Storage.Drivers}).preservesLocalVolumes(), runefile)
	}
	assert.True(t, (&Options{StoragePreserveOnDelete: true}).preservesLocalVolumes())
}

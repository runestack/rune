package server

import (
	"context"
	"encoding/json"
	"testing"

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
	rs := newReleaseService(orchestrator.NewFakeOrchestrator(), st, service.NewVolumeService(st, logger), nil, logger)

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

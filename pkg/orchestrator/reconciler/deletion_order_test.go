package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/queue"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// onVolumeDelete calls back before a volume row is deleted.
type onVolumeDelete struct {
	store.Store
	before func()
}

func (s *onVolumeDelete) Delete(ctx context.Context, rt types.ResourceType, ns, name string) error {
	if rt == types.ResourceTypeVolume {
		s.before()
	}
	return s.Store.Delete(ctx, rt, ns, name)
}

// A release rollback reads a stored instance-cleanup step as "no volume has
// been deleted yet", so it must be gone from the record before one is.
func TestReconcileDeletion_InstanceCleanupIsRecordedDoneBeforeVolumesGo(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	now := time.Now()
	svc := &types.Service{ID: "db", Name: "db", Namespace: "default", Metadata: &types.ServiceMetadata{
		DeletionTimestamp: &now, Finalizers: []types.FinalizerType{types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup}}}
	require.NoError(t, st.CreateService(ctx, svc))
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-db-0",
		&types.Volume{ID: "data-db-0", Name: "data-db-0", Namespace: "default", OwnerService: "default/db"}))

	deleted := 0
	stored := func() *types.Service {
		var s types.Service
		require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "db", &s))
		return &s
	}
	r := &Reconciler{logger: log.NewTestLogger(), queue: queue.New("t", queue.DefaultRateLimiter()),
		store: &onVolumeDelete{Store: st, before: func() {
			deleted++
			assert.NotContains(t, stored().Metadata.Finalizers, types.FinalizerTypeInstanceCleanup)
		}}}
	for range 2 {
		require.NoError(t, r.reconcileDeletion(ctx, stored()))
	}
	assert.Equal(t, 1, deleted)
}

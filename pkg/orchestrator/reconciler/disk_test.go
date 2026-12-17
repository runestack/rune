package reconciler

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestSyncService_WaitsWhileTheDiskIsFull(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	var free atomic.Uint64
	free.Store(100)
	st.SetDiskGuard(store.NewTestDiskGuard(&free))
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", &types.Service{
		ID: "web", Name: "web", Namespace: "default", Image: "nginx", Scale: 2,
	}))
	ic := instancectl.NewFakeController()
	r := New(st, ic, health.NewFakeController(), log.NewTestLogger())

	for i := 0; i < 5; i++ {
		// An error would requeue the key with a backoff of its own.
		require.NoError(t, r.syncService(ctx, "default/web"))
	}
	require.Empty(t, ic.CreateInstanceCalls)

	free.Store(300) // deletions and what already runs still need reconciling
	require.NoError(t, r.syncService(ctx, "default/web"))
	require.NotEmpty(t, ic.CreateInstanceCalls)
}

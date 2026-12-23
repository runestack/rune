package reconciler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestSweepsWaitWhileTheDiskIsFull(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	var free atomic.Uint64
	free.Store(100)
	st.SetDiskGuard(store.NewTestDiskGuard(&free))
	long := time.Now().Add(-30 * 24 * time.Hour)
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "prod", "web", &types.Service{ID: "web", Name: "web", Namespace: "prod", Scale: 1}))
	require.NoError(t, st.Create(ctx, types.ResourceTypeInstance, "prod", "old", &types.Instance{
		ID: "old", Namespace: "prod", ServiceName: "web", ServiceID: "web", Status: types.InstanceStatusDeleted,
		Metadata: &types.InstanceMetadata{DeletionTimestamp: &long},
	}))
	tr := runner.NewTestRunner()
	tr.Instances = map[string]*types.Instance{
		"orphan": {ID: "orphan", ContainerID: "c1", Namespace: "prod", ServiceName: "web", Status: types.InstanceStatusRunning},
	}
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(tr)
	rm.SetProcessRunner(runner.NewTestRunner())
	r := New(st, instancectl.NewController(st, rm, log.NewTestLogger()), health.NewFakeController(), log.NewTestLogger())
	sweep := func() (old error) {
		r.runHousekeeping(ctx)
		require.NoError(t, r.runGarbageCollection(ctx))
		return st.Get(ctx, types.ResourceTypeInstance, "prod", "old", &types.Instance{})
	}
	require.NoError(t, sweep())
	require.Empty(t, tr.RemovedInstances)

	free.Store(300)
	require.ErrorIs(t, sweep(), store.ErrNotFound)
	require.Equal(t, []string{"orphan"}, tr.RemovedInstances)
}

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

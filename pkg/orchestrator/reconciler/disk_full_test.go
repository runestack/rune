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

// fillingRunner is a container start whose image uses up the disk.
type fillingRunner struct {
	*runner.TestRunner
	free *atomic.Uint64
}

func (r fillingRunner) Start(ctx context.Context, i *types.Instance) error {
	r.free.Store(100)
	time.AfterFunc(50*time.Millisecond, func() { r.free.Store(2000) })
	return r.TestRunner.Start(ctx, i)
}

func TestReconciler_RecordsTheInstanceOnceThereIsSpaceAgain(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	ctx := context.Background()
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", &types.Service{
		ID: "web", Name: "web", Namespace: "default", Image: "nginx", Scale: 1, Runtime: types.RuntimeTypeContainer,
		Metadata: &types.ServiceMetadata{Generation: 1, TemplateGeneration: 1},
	}))
	tr := runner.NewTestRunner()
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(fillingRunner{tr, &free})
	rm.SetProcessRunner(runner.NewTestRunner())
	r := New(st, instancectl.NewController(st, rm, log.NewTestLogger()), health.NewFakeController(), log.NewTestLogger())
	require.NoError(t, r.Start(ctx))
	defer r.Stop()

	require.Eventually(t, func() bool {
		var instances []types.Instance
		require.NoError(t, st.List(ctx, types.ResourceTypeInstance, "default", &instances))
		return len(instances) == 1 && instances[0].Status == types.InstanceStatusRunning
	}, 5*time.Second, 20*time.Millisecond)
	require.Len(t, tr.CreatedInstances, 1)
}

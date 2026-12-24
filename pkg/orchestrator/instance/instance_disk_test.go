package instance

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// fillingStore takes the new instance's record and refuses what follows.
type fillingStore struct{ *store.TestStore }

func (s fillingStore) Update(context.Context, types.ResourceType, string, string, interface{}, ...store.UpdateOption) error {
	return store.ErrDiskSpace
}

// Without its record, the container would be created again at every reconcile.
func TestCreateInstance_NoContainerIfTheDiskFillsUp(t *testing.T) {
	ctx, st, _, _ := setupTestController(t)
	service := instanceControllerCreateTestService(ctx, t, st, "web", types.RestartPolicyAlways)
	tr := runner.NewTestRunner()
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(tr)
	c := NewController(fillingStore{st}, rm, log.NewTestLogger())

	_, err := c.CreateInstance(ctx, service, "web-0", 0)
	require.ErrorIs(t, err, store.ErrDiskSpace)
	require.Empty(t, tr.CreatedInstances)
}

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

// An instance whose container runs but whose record says Starting gets no
// traffic, and nothing would correct it later.
func TestCreateInstance_IsRecordedOnceThereIsSpaceAgain(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	ctx := store.WaitForDisk(context.Background(), nil)
	service := &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "nginx", Scale: 1, Runtime: types.RuntimeTypeContainer}
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", service))
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(fillingRunner{runner.NewTestRunner(), &free})
	c := NewController(st, rm, log.NewTestLogger())

	inst, err := c.CreateInstance(ctx, service, "web-0", 0)
	require.NoError(t, err)
	stored, err := st.GetInstanceByID(ctx, "default", inst.ID)
	require.NoError(t, err)
	require.Equal(t, types.InstanceStatusRunning, stored.Status)
}

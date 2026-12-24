package reconciler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// leftovers is a controller whose runner has containers without a record.
type leftovers struct {
	*instancectl.FakeController
	running map[string]*instancectl.RunningInstance
	delete  func(ctx context.Context, instance *types.Instance) error
}

// DeleteInstance, unlike the fake's, can run for several instances at a time.
func (l leftovers) DeleteInstance(ctx context.Context, instance *types.Instance) error {
	return l.delete(ctx, instance)
}

func (l leftovers) CollectRunningInstances(context.Context) (map[string]*instancectl.RunningInstance, []types.RunnerType, error) {
	return l.running, nil, nil
}

// Nothing on the node answers before Start returns, and a service that failed
// to start is tried again by the resync. So leftover containers must hold up
// neither, nor Stop.
func TestStart_DoesNotWaitForLeftoverContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		svc := &types.Service{ID: "web", Name: "web", Namespace: "default"}
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, svc))

		running := map[string]*instancectl.RunningInstance{}
		for i := range 2*orphanCleanupLimit + 1 {
			id := fmt.Sprint("left-", i)
			running[id] = &instancectl.RunningInstance{Instance: &types.Instance{
				ID: id, ServiceName: svc.Name, Namespace: svc.Namespace, Status: types.InstanceStatusRunning}}
		}
		var begun, done atomic.Int32
		remove := func(ctx context.Context, _ *types.Instance) error {
			begun.Add(1)
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Second):
				done.Add(1)
			}
			return ctx.Err()
		}
		r := New(st, leftovers{instancectl.NewFakeController(), running, remove}, nil, log.NewTestLogger())

		began := time.Now()
		require.NoError(t, r.Start(ctx))
		assert.Zero(t, time.Since(began))

		time.Sleep(19 * time.Second)
		assert.EqualValues(t, orphanCleanupLimit, begun.Load())
		queued := r.queue.Stats().Adds
		time.Sleep(6 * time.Second)
		assert.EqualValues(t, orphanCleanupLimit, done.Load())
		assert.Greater(t, r.queue.Stats().Adds, queued, "the service isn't tried again once its leftover is gone")
		queued = r.queue.Stats().Adds

		time.Sleep(10 * time.Second) // past the first resync
		assert.Greater(t, r.queue.Stats().Adds, queued, "no resync")
		stopping := time.Now()
		r.Stop()
		assert.Zero(t, time.Since(stopping))
		assert.EqualValues(t, 2*orphanCleanupLimit, begun.Load(), "the last is left for the next start")
	})
}

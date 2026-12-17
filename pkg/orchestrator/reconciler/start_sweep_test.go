package reconciler

import (
	"context"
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
		for _, id := range []string{"a", "b", "c"} {
			running[id] = &instancectl.RunningInstance{Instance: &types.Instance{
				ID: id, ServiceName: svc.Name, Namespace: svc.Namespace, Status: types.InstanceStatusRunning}}
		}
		var begun, done atomic.Int32
		fake := instancectl.NewFakeController()
		fake.DeleteInstanceFunc = func(ctx context.Context, _ *types.Instance) error {
			begun.Add(1)
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Second):
				done.Add(1)
			}
			return ctx.Err()
		}
		r := New(st, leftovers{fake, running}, nil, log.NewTestLogger())

		began := time.Now()
		require.NoError(t, r.Start(ctx))
		assert.Zero(t, time.Since(began))

		time.Sleep(time.Second)
		queued := r.queue.Stats().Adds
		time.Sleep(34 * time.Second) // past the first resync
		assert.Greater(t, r.queue.Stats().Adds, queued, "no resync")
		assert.EqualValues(t, 1, done.Load())
		stopping := time.Now()
		r.Stop()
		assert.Zero(t, time.Since(stopping))
		assert.EqualValues(t, 2, begun.Load(), "the third is left for the next start")
	})
}

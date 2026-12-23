package instance

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// conflictStore has another write to the instance get in the way of the one
// that marks it Running. Only UpdateFunc tries again then.
type conflictStore struct{ *store.TestStore }

func (s conflictStore) Update(ctx context.Context, rt types.ResourceType, ns, name string, resource any, opts ...store.UpdateOption) error {
	if inst, ok := resource.(*types.Instance); ok && inst.Status == types.InstanceStatusRunning {
		return errors.New("Transaction Conflict. Please retry")
	}
	return s.TestStore.Update(ctx, rt, ns, name, resource, opts...)
}

func TestCreateInstance_IsRunningDespiteAConflictingWrite(t *testing.T) {
	ctx := context.Background()
	st := conflictStore{store.NewTestStore()}
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(runner.NewTestRunner())
	rm.SetProcessRunner(runner.NewTestRunner())
	c := NewController(st, rm, log.NewTestLogger())
	svc := &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "web", Runtime: "container", Scale: 1}
	require.NoError(t, st.CreateService(ctx, svc))

	inst, err := c.CreateInstance(ctx, svc, "web-0", 0)
	require.NoError(t, err)
	stored := &types.Instance{}
	require.NoError(t, st.Get(ctx, types.ResourceTypeInstance, "default", inst.ID, stored))
	assert.Equal(t, types.InstanceStatusRunning, stored.Status)
	assert.NotNil(t, stored.ContainerEverCreatedAt)
}

// startHook runs while the container starts.
type startHook struct {
	*runner.TestRunner
	onStart func(instance *types.Instance)
}

func (r startHook) Start(ctx context.Context, instance *types.Instance) error {
	r.onStart(instance)
	return r.TestRunner.Start(ctx, instance)
}

// The instance can be deleted, restarted or stopped while its container starts.
func TestCreateInstance_LeavesATeardownAlone(t *testing.T) {
	for during, after := range map[types.InstanceStatus]types.InstanceStatus{
		types.InstanceStatusTerminating: types.InstanceStatusTerminating,
		types.InstanceStatusDeleted:     types.InstanceStatusDeleted,
		types.InstanceStatusFailed:      types.InstanceStatusFailed,
		// Its container runs now, and no reconcile would look at a Stopped one again.
		types.InstanceStatusStopped: types.InstanceStatusRunning,
	} {
		t.Run(string(during), func(t *testing.T) {
			ctx := context.Background()
			st := store.NewTestStore()
			docker := startHook{runner.NewTestRunner(), func(instance *types.Instance) {
				var fresh types.Instance
				require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeInstance, "default", instance.ID, &fresh, func() error {
					fresh.Status, fresh.StatusMessage = during, "by somebody else"
					return nil
				}))
			}}
			rm := manager.NewTestRunnerManager(nil)
			rm.SetDockerRunner(docker)
			rm.SetProcessRunner(docker)
			c := NewController(st, rm, log.NewTestLogger())
			svc := &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "web", Runtime: "container", Scale: 1,
				Metadata: &types.ServiceMetadata{}}
			require.NoError(t, st.CreateService(ctx, svc))

			inst, err := c.CreateInstance(ctx, svc, "web-0", 0)
			require.NoError(t, err)
			assert.Equal(t, after, inst.Status)
			stored := &types.Instance{}
			require.NoError(t, st.Get(ctx, types.ResourceTypeInstance, "default", inst.ID, stored))
			assert.Equal(t, after, stored.Status)
			if after == during {
				assert.Equal(t, "by somebody else", stored.StatusMessage)
			}
			require.NotNil(t, stored.ContainerEverCreatedAt)
			if after == types.InstanceStatusFailed {
				assert.Equal(t, CompatBroken, c.ClassifyInstance(ctx, stored, svc).Class, "it must be replaced")
			}
		})
	}
}

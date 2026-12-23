package reconciler

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A restart whose last write is refused for space leaves the instance
// Terminating with its container stopped. The first reconcile once there is
// room ends it as the restart would have: one replacement, with the same name
// and restart count, so the CrashLoopBackoff goes on from the same place, and
// the old container isn't started again.
func TestRestart_ARefusedFailedMarkIsRepairedOnTheNextReconcile(t *testing.T) {
	restarted := afterRestart(t, false)
	refused := afterRestart(t, true)
	assert.Equal(t, restarted, refused)
	assert.Contains(t, restarted[0], "restarts=1")
}

func afterRestart(t *testing.T, refuse bool) []string {
	t.Helper()
	ctx, st, sr, r, svc := repairFixture(t, true)
	sr.stale = map[string]string{}
	full := &refuseFailedMark{TestStore: st}
	useRunner(r, full, sr)
	inst, err := st.GetInstanceByID(ctx, "default", "api-1")
	require.NoError(t, err)
	sr.CreatedInstances, sr.StartedInstances = nil, nil

	full.armed.Store(refuse)
	err = r.instanceController.(*instancectl.Controller).RestartInstance(ctx, inst, instancectl.RestartReasonHealthCheckFailure)
	if refuse {
		require.ErrorIs(t, err, store.ErrDiskSpace)
		left, err := st.GetInstanceByID(ctx, "default", "api-1")
		require.NoError(t, err)
		require.Equal(t, types.InstanceStatusTerminating, left.Status)
		require.Contains(t, sr.StoppedInstances, "api-1")
	} else {
		require.NoError(t, err)
	}
	full.armed.Store(false)
	require.NoError(t, r.reconcileService(ctx, reload(t, ctx, st, svc)))

	var out []string
	for _, i := range liveInstances(t, ctx, st) {
		if i.Status == types.InstanceStatusFailed || i.ID == "api-0" || i.ID == "api-2" {
			continue // a restart keeps its old record for the logs; a refused one can't
		}
		restarts := 0
		if i.Metadata != nil {
			restarts = i.Metadata.RestartCount
		}
		out = append(out, fmt.Sprintf("%s status=%s restarts=%d attempts=%d new=%v",
			i.Name, i.Status, restarts, i.CreateAttempts, i.ID != "api-1"))
	}
	slices.Sort(out)
	assert.NotContains(t, sr.StartedInstances, "api-1", "the old container")
	return append(out, fmt.Sprintf("created=%d", len(sr.CreatedInstances)))
}

// refuseFailedMark refuses, while armed, the write that marks an instance
// Failed.
type refuseFailedMark struct {
	*store.TestStore
	armed atomic.Bool
}

func (s *refuseFailedMark) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, func() error {
		if err := mutate(); err != nil {
			return err
		}
		if inst, ok := target.(*types.Instance); ok && inst.Status == types.InstanceStatusFailed && s.armed.Load() {
			return fmt.Errorf("mark instance failed: %w", store.ErrDiskSpace)
		}
		return nil
	}, opts...)
}

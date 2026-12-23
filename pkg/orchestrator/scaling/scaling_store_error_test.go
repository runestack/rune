package scaling

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errStore = errors.New("i/o error")

// failingStore fails the next completions of an operation, and the next read
// of one after a step.
type failingStore struct {
	*store.TestStore
	completions     atomic.Int32 // completions still to fail
	readAfterStep   atomic.Bool  // fail one read of an operation after the next step
	armedAfterStep  atomic.Bool
	failedCompletes atomic.Int32
}

func (s *failingStore) Update(ctx context.Context, rt types.ResourceType, ns, name string, resource interface{}, opts ...store.UpdateOption) error {
	if op, ok := resource.(*types.ScalingOperation); ok && op.Status == types.ScalingOperationStatusCompleted &&
		s.completions.Add(-1) >= 0 {
		s.failedCompletes.Add(1)
		return errStore
	}
	return s.TestStore.Update(ctx, rt, ns, name, resource, opts...)
}

func (s *failingStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, fn func() error, opts ...store.UpdateOption) error {
	err := s.TestStore.UpdateFunc(ctx, rt, ns, name, target, fn, opts...)
	if err == nil && rt == types.ResourceTypeService && s.readAfterStep.Load() {
		s.armedAfterStep.Store(true)
	}
	return err
}

func (s *failingStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, out interface{}) error {
	if rt == types.ResourceTypeScalingOperation && s.armedAfterStep.CompareAndSwap(true, false) {
		s.readAfterStep.Store(false)
		return errStore
	}
	return s.TestStore.Get(ctx, rt, ns, name, out)
}

func startFailing(t *testing.T, scale int) (*failingStore, Controller) {
	t.Helper()
	st := &failingStore{TestStore: store.NewTestStore()}
	st.completions.Store(-1 << 20)
	require.NoError(t, st.Create(context.Background(), types.ResourceTypeService, "default", "web", newestTestService(scale)))
	c := NewController(st, log.NewTestLogger())
	require.NoError(t, c.Start(context.Background()))
	t.Cleanup(c.Stop)
	return st, c
}

func onlyOp(t *testing.T, st *failingStore) types.ScalingOperation {
	t.Helper()
	var ops []types.ScalingOperation
	require.NoError(t, st.List(context.Background(), types.ResourceTypeScalingOperation, "default", &ops))
	require.Len(t, ops, 1)
	return ops[0]
}

// A store error on recording an applied scale is tried again, not left for
// the next start.
func TestScaling_ACompletionIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startFailing(t, 1)
		st.completions.Store(1)
		scaleTo(t, c, 1, 3, false)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, 3, scalingTestScale(t, st.TestStore, "default", "web"))
		assert.Equal(t, int32(1), st.failedCompletes.Load())
		assert.Equal(t, types.ScalingOperationStatusCompleted, onlyOp(t, st).Status)
	})
}

// A gradual operation whose completion can't be recorded stays in progress,
// rather than reporting an applied scale as failed, and the next step
// completes it.
func TestScaling_AGradualCompletionIsNotFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startFailing(t, 2)
		st.completions.Store(completeAttempts)
		scaleTo(t, c, 2, 3, true)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, 3, scalingTestScale(t, st.TestStore, "default", "web"))
		assert.Equal(t, types.ScalingOperationStatusInProgress, onlyOp(t, st).Status)

		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, types.ScalingOperationStatusCompleted, onlyOp(t, st).Status)
	})
}

// A failed read after a step doesn't stop the operation's steps.
func TestScaling_AFailedReadDoesNotStopTheSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startFailing(t, 1)
		st.readAfterStep.Store(true)
		scaleTo(t, c, 1, 4, true)
		synctest.Wait()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		assert.False(t, st.readAfterStep.Load(), "the read failed")
		assert.Equal(t, 4, scalingTestScale(t, st.TestStore, "default", "web"))
		assert.Equal(t, types.ScalingOperationStatusCompleted, onlyOp(t, st).Status)
	})
}

// Recovery that finds the scale applied but can't record the completion
// leaves the operation in progress, not failed.
func TestScaling_RecoveryDoesNotFailAnAppliedScale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := &failingStore{TestStore: store.NewTestStore()}
		st.completions.Store(completeAttempts)
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(3)))
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "op", &types.ScalingOperation{
			ID: "op", Namespace: "default", ServiceName: "web", ServiceID: "web-id", CurrentScale: 1, TargetScale: 3,
			StartTime: time.Now(), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))
		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		defer c.Stop()
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, int32(completeAttempts), st.failedCompletes.Load())
		assert.Equal(t, types.ScalingOperationStatusInProgress, onlyOp(t, st).Status)
	})
}

// A completion that can't be recorded is retried for an hour, then left to
// the next start, which completes it.
func TestScaling_AnUnrecordedCompletionIsRetriedForAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, c := startFailing(t, 2)
		st.completions.Store(1 << 20)
		scaleTo(t, c, 2, 3, true)
		time.Sleep(resumeWithin + time.Minute)
		synctest.Wait()
		tries := st.failedCompletes.Load()
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Equal(t, tries, st.failedCompletes.Load(), "no retries after the hour")
		assert.Equal(t, types.ScalingOperationStatusInProgress, onlyOp(t, st).Status)
		c.Stop()

		st.completions.Store(0)
		next := NewController(st, log.NewTestLogger())
		require.NoError(t, next.Start(context.Background()))
		defer next.Stop()
		synctest.Wait()
		assert.Equal(t, types.ScalingOperationStatusCompleted, onlyOp(t, st).Status, "applied, though two hours ago")
	})
}

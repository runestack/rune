package scaling

import (
	"context"
	"fmt"
	"slices"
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

func finishedOp(id, service, serviceID string, started, ended time.Time) types.ScalingOperation {
	return types.ScalingOperation{ID: id, Namespace: "default", ServiceName: service, ServiceID: serviceID,
		TargetScale: 1, StartTime: started, EndTime: ended, Status: types.ScalingOperationStatusCompleted}
}

func ids(ops []*types.ScalingOperation) []string {
	var out []string
	for _, op := range ops {
		out = append(out, op.ID)
	}
	slices.Sort(out)
	return out
}

// The newest ten are picked as recovery ranks them, by when they were asked
// for, even where a clock that jumped put their ends in another order.
func TestPrunable_KeepsTheNewestTenAsRecoveryRanksThem(t *testing.T) {
	now := time.Now()
	web := newestTestService(1)
	var ops []types.ScalingOperation
	for i := range 12 {
		started := now.Add(-5*time.Hour + time.Duration(i)*time.Minute)
		ended := now.Add(-2*time.Hour - time.Duration(i)*time.Minute) // later asked, earlier ended
		ops = append(ops, finishedOp(fmt.Sprintf("op-%02d", i), "web", "web-id", started, ended))
	}
	old := prunable(ops, []types.Service{*web}, now)
	assert.Equal(t, []string{"op-00", "op-01"}, ids(old))

	kept := slices.DeleteFunc(slices.Clone(ops), func(op types.ScalingOperation) bool {
		return slices.Contains(ids(old), op.ID)
	})
	assert.Equal(t, newestFor(web, ops).ID, newestFor(web, kept).ID)
}

func TestPrunable_WhoseOperationsTheyAre(t *testing.T) {
	now := time.Now()
	long, recent := now.Add(-2*time.Hour), now.Add(-time.Minute)
	var ops []types.ScalingOperation
	for i := range 10 { // the service's newest ten, recorded with its ID
		ops = append(ops, finishedOp(fmt.Sprintf("web-%d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long))
	}
	ops = append(ops,
		finishedOp("unrecorded", "web", "", long.Add(-time.Hour), long),       // ranks with web, eleventh
		finishedOp("unrecorded-newest", "web", "", long.Add(time.Hour), long), // ranks with web, first
		finishedOp("earlier-service", "web", "old-id", long.Add(time.Hour), long),
		finishedOp("gone-service", "gone", "gone-id", long, long),
		finishedOp("gone-but-recent", "gone", "gone-id", recent, recent),
		types.ScalingOperation{ID: "running", Namespace: "default", ServiceName: "gone", ServiceID: "gone-id",
			StartTime: long, Status: types.ScalingOperationStatusInProgress},
	)
	old := prunable(ops, []types.Service{*newestTestService(1)}, now)
	assert.Equal(t, []string{"earlier-service", "gone-service", "unrecorded", "web-0"}, ids(old))
}

// An operation that changed since the sweep read it is left.
func TestPrune_LeavesAnOperationChangedSinceItWasRead(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
	long := time.Now().Add(-3 * time.Hour)
	for i := range 12 {
		op := finishedOp(fmt.Sprintf("op-%02d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long)
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
	}
	changing := &changeAfterList{TestStore: st, id: "op-00"}
	c := NewController(changing, log.NewTestLogger()).(*scalingController)
	c.prune(ctx)

	var left []types.ScalingOperation
	require.NoError(t, st.List(ctx, types.ResourceTypeScalingOperation, "default", &left))
	var leftIDs []string
	for _, op := range left {
		leftIDs = append(leftIDs, op.ID)
	}
	assert.Contains(t, leftIDs, "op-00", "changed after the read")
	assert.NotContains(t, leftIDs, "op-01")
}

// changeAfterList rewrites one operation's end right after it is listed.
type changeAfterList struct {
	*store.TestStore
	id string
}

func (s *changeAfterList) ListAll(ctx context.Context, rt types.ResourceType, out interface{}) error {
	if err := s.TestStore.ListAll(ctx, rt, out); err != nil || rt != types.ResourceTypeScalingOperation {
		return err
	}
	var op types.ScalingOperation
	if err := s.Get(ctx, rt, "default", s.id, &op); err != nil {
		return err
	}
	op.EndTime = time.Now()
	return s.Update(ctx, rt, "default", s.id, &op)
}

// On a full disk the sweep is refused rather than waiting, even under a
// context that waits for space, and stops; the next sweep goes on.
func TestPrune_AFullDiskWaitsForTheNextSweep(t *testing.T) {
	ctx := context.Background()
	var free atomic.Uint64
	free.Store(10_000)
	st := store.OpenTestBadgerStore(t, &free)
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
	long := time.Now().Add(-3 * time.Hour)
	for i := range 12 {
		op := finishedOp(fmt.Sprintf("op-%02d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long)
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
	}
	hook := &deleteHook{Store: st}
	c := NewController(hook, log.NewTestLogger()).(*scalingController)

	free.Store(100)
	waiting, cancel := context.WithTimeout(store.WaitForDisk(ctx, nil), 5*time.Second)
	defer cancel()
	c.prune(waiting)
	require.NoError(t, waiting.Err(), "refused, not waited for")
	assert.Equal(t, int64(1), hook.deletes.Load(), "stopped at the first refusal")
	assert.Equal(t, 12, countOps(t, st))

	free.Store(10_000)
	c.prune(ctx)
	assert.Equal(t, 10, countOps(t, st))
}

type deleteHook struct {
	store.Store
	deletes atomic.Int64
	onFirst func()
}

func (s *deleteHook) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	if s.deletes.Add(1) == 1 && s.onFirst != nil {
		s.onFirst()
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

func countOps(t *testing.T, st store.Store) int {
	t.Helper()
	var ops []types.ScalingOperation
	require.NoError(t, st.ListAll(context.Background(), types.ResourceTypeScalingOperation, &ops))
	return len(ops)
}

// A sweep runs at start and then hourly: the operation of a service that is
// gone, ended by recovery, goes once it has been over for an hour.
func TestScaling_SweepsAtStartAndThenHourly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		long := time.Now().Add(-3 * time.Hour)
		for i := range 25 {
			op := finishedOp(fmt.Sprintf("op-%02d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long)
			require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
		}
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", "ghost", &types.ScalingOperation{
			ID: "ghost", Namespace: "default", ServiceName: "ghost", ServiceID: "ghost-id", TargetScale: 0,
			StartTime: time.Now().Add(-time.Minute), Status: types.ScalingOperationStatusInProgress, Mode: types.ScalingModeImmediate}))

		c := NewController(st, log.NewTestLogger())
		require.NoError(t, c.Start(ctx))
		defer c.Stop()
		synctest.Wait()
		var ghost types.ScalingOperation
		require.NoError(t, st.Get(ctx, types.ResourceTypeScalingOperation, "default", "ghost", &ghost))
		require.Equal(t, types.ScalingOperationStatusFailed, ghost.Status, "recovery ends it")
		assert.Equal(t, 11, countOps(t, st), "the newest ten of web, and the one just ended")

		time.Sleep(2*pruneEvery + time.Second)
		synctest.Wait()
		assert.Equal(t, 10, countOps(t, st))
	})
}

// Thousands to delete after an update hold up neither a scale request nor
// runed's stop.
func TestScaling_ASweepHoldsNothingUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st := store.NewTestStore()
		require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
		long := time.Now().Add(-3 * time.Hour)
		for i := range 2500 {
			op := finishedOp(fmt.Sprintf("op-%04d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long)
			require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
		}
		scaled := make(chan struct{})
		hook := &deleteHook{Store: st}
		c := NewController(hook, log.NewTestLogger())
		hook.onFirst = func() { // mid-sweep, a scale request must go through
			scaleTo(t, c, 1, 3, false)
			for i := 0; i < 100 && scalingTestScale(t, st, "default", "web") != 3; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			assert.Equal(t, 3, scalingTestScale(t, st, "default", "web"), "a scale request during the sweep")
			close(scaled)
		}
		require.NoError(t, c.Start(ctx))
		<-scaled
		time.Sleep(pruneBatchPause / 2) // in the pause after the first batch
		c.Stop()
		deleted := hook.deletes.Load()
		assert.Positive(t, deleted)
		assert.Less(t, deleted, int64(2490), "stopped mid-sweep")
	})
}

// A `rune stop` waiting on its request reads that operation and the one that
// superseded it to say why it ended; a sweep leaves both.
func TestScaling_AWaitingStopStillGetsItsReason(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
	long, now := time.Now().Add(-3*time.Hour), time.Now()
	for i := range 20 {
		op := finishedOp(fmt.Sprintf("old-%02d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long)
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
	}
	stop := finishedOp("stop", "web", "web-id", now.Add(-2*time.Minute), now.Add(-time.Minute))
	stop.TargetScale, stop.Status, stop.SupersededBy = 0, types.ScalingOperationStatusCancelled, "later"
	stop.FailureReason = "superseded by a later request to scale to 0"
	later := finishedOp("later", "web", "web-id", now.Add(-time.Minute), now)
	later.TargetScale = 0
	for _, op := range []*types.ScalingOperation{&stop, &later} {
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, op))
	}

	NewController(st, log.NewTestLogger()).(*scalingController).prune(ctx)
	var read types.ScalingOperation
	require.NoError(t, st.Get(ctx, types.ResourceTypeScalingOperation, "default", "stop", &read))
	assert.Equal(t, stop.FailureReason, read.FailureReason)
	require.NoError(t, st.Get(ctx, types.ResourceTypeScalingOperation, "default", read.SupersededBy, &read))
	assert.Equal(t, types.ScalingOperationStatusCompleted, read.Status)
	assert.Equal(t, 10, countOps(t, st))
}

// On Badger a delete's event carries the record as a map; the controller's
// own watch must not log it as an operation it cannot read.
func TestPrune_ASweepOnBadgerLogsNoError(t *testing.T) {
	ctx := context.Background()
	var free atomic.Uint64
	free.Store(10_000)
	st := store.OpenTestBadgerStore(t, &free)
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", newestTestService(1)))
	long := time.Now().Add(-3 * time.Hour)
	for i := range 15 {
		op := finishedOp(fmt.Sprintf("op-%02d", i), "web", "web-id", long.Add(time.Duration(i)*time.Second), long)
		require.NoError(t, st.Create(ctx, types.ResourceTypeScalingOperation, "default", op.ID, &op))
	}
	c := NewController(st, log.NewTestLogger()).(*scalingController)
	logs := log.NewTestLogger()
	c.logger = logs
	require.NoError(t, c.Start(ctx))
	require.Eventually(t, func() bool { return countOps(t, st) == 10 }, 10*time.Second, 20*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // for the delete events to reach the watch
	c.Stop()
	for _, e := range logs.GetEntries() {
		assert.Less(t, e.Level, log.ErrorLevel, e.Message)
	}
	assert.True(t, slices.ContainsFunc(logs.GetEntries(), func(e log.TestEntry) bool {
		return e.Message == "Deleted old scaling operations"
	}), "the sweep ran with this logger")
}

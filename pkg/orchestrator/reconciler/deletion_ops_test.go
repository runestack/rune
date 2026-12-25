package reconciler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func putOp(t *testing.T, st store.Store, op types.DeletionOperation) {
	t.Helper()
	op.Namespace = "default"
	if op.ServiceName == "" {
		op.ServiceName = "web"
	}
	if op.Status == "" {
		op.Status = types.DeletionOperationStatusDeletingInstances
	}
	require.NoError(t, st.Create(context.Background(), types.ResourceTypeDeletionOperation, "default", op.ID, &op))
}

func getOp(t *testing.T, st store.Store, id string) types.DeletionOperation {
	t.Helper()
	var op types.DeletionOperation
	require.NoError(t, st.Get(context.Background(), types.ResourceTypeDeletionOperation, "default", id, &op))
	return op
}

func reconcilerOver(st store.Store) *Reconciler {
	return New(st, instancectl.NewFakeController(), health.NewFakeController(), log.NewTestLogger())
}

// beforeDelete runs just before a service record is removed.
type beforeDelete struct {
	*store.TestStore
	run func()
}

func (s *beforeDelete) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, v interface{}, check func() error, opts ...store.UpdateOption) error {
	if s.run != nil {
		run := s.run
		s.run = nil
		run()
	}
	return s.TestStore.DeleteFunc(ctx, rt, ns, name, v, check, opts...)
}

// Every delete that raced gets an answer, and not before the service is gone.
func TestDeletionOps_AllCompleteOnceTheRecordIsGone(t *testing.T) {
	ctx := context.Background()
	st := &beforeDelete{TestStore: setupStore(t)}
	svc := tombstonedService("default", "web", 0, false)
	require.NoError(t, st.CreateService(ctx, svc))
	putOp(t, st, types.DeletionOperation{ID: "one", ServiceID: "web", TotalInstances: 2})
	putOp(t, st, types.DeletionOperation{ID: "two", ServiceID: "web"})
	putOp(t, st, types.DeletionOperation{ID: "other", ServiceName: "api", ServiceID: "api"})
	st.run = func() {
		require.False(t, getOp(t, st, "one").Status.Finished(), "reported done before it was")
	}
	require.NoError(t, reconcilerOver(st).reconcileDeletion(ctx, svc))
	for _, id := range []string{"one", "two"} {
		op := getOp(t, st, id)
		require.Equal(t, types.DeletionOperationStatusCompleted, op.Status, id)
		require.Equal(t, op.TotalInstances, op.DeletedInstances)
		require.NotNil(t, op.EndTime)
	}
	require.False(t, getOp(t, st, "other").Status.Finished())
}

// An operator's delete that arrives just before the record is removed is
// recorded on the operation first.
func TestDeletionOps_ALateRequestIsRecordedBeforeTheRecordGoes(t *testing.T) {
	ctx := context.Background()
	st := &beforeDelete{TestStore: setupStore(t)}
	svc := tombstonedService("default", "web", 0, false)
	require.NoError(t, st.CreateService(ctx, svc))
	putOp(t, st, types.DeletionOperation{ID: "op", ServiceID: "web"})
	var stored types.Service
	st.run = func() {
		require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &stored, func() error {
			md := *stored.Metadata
			md.DeletionRequested = true
			stored.Metadata = &md
			return nil
		}))
	}
	r := reconcilerOver(st)
	require.NoError(t, r.reconcileDeletion(ctx, svc))
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &stored), "removed without recording who asked")
	st.run = func() { require.True(t, getOp(t, st, "op").Requested) }
	require.NoError(t, r.reconcileDeletion(ctx, &stored))
	require.Equal(t, types.DeletionOperationStatusCompleted, getOp(t, st, "op").Status)
}

// What a server left open ends by what became of the service.
func TestDeletionOps_SettledAtStartup(t *testing.T) {
	started := time.Now()
	deleting := tombstonedService("default", "web", 0, false, types.FinalizerTypeInstanceCleanup)
	live := func(id string, created time.Time) *types.Service {
		return &types.Service{ID: id, Name: "web", Namespace: "default", Metadata: &types.ServiceMetadata{CreatedAt: created}}
	}
	for name, tc := range map[string]struct {
		service *types.Service
		opFor   string
		want    types.DeletionOperationStatus
	}{
		"gone":                         {nil, "web", types.DeletionOperationStatusCompleted},
		"replaced":                     {live("new", started), "web", types.DeletionOperationStatusCompleted},
		"replaced, no ID on operation": {live("new", started.Add(time.Minute)), "", types.DeletionOperationStatusCompleted},
		"restored":                     {live("web", started.Add(-time.Hour)), "web", types.DeletionOperationStatusFailed},
		"restored, no ID on operation": {live("web", started.Add(-time.Hour)), "", types.DeletionOperationStatusFailed},
		"still being deleted":          {deleting, "web", types.DeletionOperationStatusRunningFinalizers},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := setupStore(t)
			if tc.service != nil {
				require.NoError(t, st.CreateService(ctx, tc.service))
			}
			putOp(t, st, types.DeletionOperation{ID: "op", ServiceID: tc.opFor, StartTime: started,
				Status: types.DeletionOperationStatusRunningFinalizers})
			reconcilerOver(st).settleAllDeletionOps(ctx)
			op := getOp(t, st, "op")
			require.Equal(t, tc.want, op.Status)
			require.Equal(t, tc.want == types.DeletionOperationStatusFailed, op.FailureReason != "")
		})
	}
}

// A stuck teardown retries for as long as it is stuck, and every write is kept.
func TestDeletionOps_RetriesDoNotRewriteTheOperation(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	svc := tombstonedService("default", "web", 0, false)
	putOp(t, st, types.DeletionOperation{ID: "op", ServiceID: "web"})
	writes, err := st.Watch(ctx, types.ResourceTypeDeletionOperation, "default")
	require.NoError(t, err)
	r := reconcilerOver(st)
	for range 5 {
		r.setDeletionOpStatus(ctx, svc, types.DeletionOperationStatusRunningFinalizers)
	}
	time.Sleep(50 * time.Millisecond)
	require.Len(t, writes, 1)
}

// Progress on a later delete must not reopen a finished operation.
func TestDeletionOps_ProgressLeavesFinishedOnesAlone(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	putOp(t, st, types.DeletionOperation{ID: "op", ServiceID: "web"})
	r := reconcilerOver(st)
	stale := getOp(t, st, "op")
	require.NoError(t, r.updateDeletionOp(ctx, &stale, func(op *types.DeletionOperation) { op.Status = types.DeletionOperationStatusFailed }))
	require.NoError(t, r.updateDeletionOp(ctx, &stale, func(op *types.DeletionOperation) { op.Status = types.DeletionOperationStatusRunningFinalizers }))
	require.Equal(t, types.DeletionOperationStatusFailed, getOp(t, st, "op").Status)
}

func TestDeletionOps_StartSettlesWhatWasLeftOpen(t *testing.T) {
	st := setupStore(t)
	putOp(t, st, types.DeletionOperation{ID: "op", ServiceID: "web"})
	r := reconcilerOver(st)
	require.NoError(t, r.Start(context.Background()))
	defer r.Stop()
	require.Equal(t, types.DeletionOperationStatusCompleted, getOp(t, st, "op").Status)
}

// Settling what an older server left open must not keep runed from starting
// on a full disk.
func TestDeletionOps_AFullDiskHoldsNothingUp(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	op := types.DeletionOperation{ID: "op", Namespace: "default", ServiceName: "web", ServiceID: "web",
		Status: types.DeletionOperationStatusDeletingInstances}
	require.NoError(t, st.Create(context.Background(), types.ResourceTypeDeletionOperation, "default", op.ID, &op))
	free.Store(100)

	r := reconcilerOver(st)
	started := make(chan error, 1)
	go func() { started <- r.Start(context.Background()) }()
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Start waited for space")
	}
	r.Stop()
}

// Who asked must be on record before the record goes, so a failure to write
// it keeps the record for another try.
func TestDeletionOps_KeepsTheRecordUntilTheRequestIsRecorded(t *testing.T) {
	ctx := context.Background()
	st := &refuseOps{TestStore: setupStore(t)}
	svc := tombstonedService("default", "web", 0, false)
	svc.Metadata.DeletionRequested = true
	require.NoError(t, st.CreateService(ctx, svc))
	putOp(t, st, types.DeletionOperation{ID: "op", ServiceID: "web"})
	st.refuse = true
	r := reconcilerOver(st)
	require.Error(t, r.reconcileDeletion(ctx, svc))
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &types.Service{}))

	st.refuse = false
	require.NoError(t, r.reconcileDeletion(ctx, svc))
	op := getOp(t, st, "op")
	require.True(t, op.Requested)
	require.Equal(t, types.DeletionOperationStatusCompleted, op.Status)
}

// refuseOps fails deletion operation writes while refuse is set.
type refuseOps struct {
	*store.TestStore
	refuse bool
}

func (s *refuseOps) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeDeletionOperation && s.refuse {
		return errors.New("store unavailable")
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

func (s *refuseOps) Create(ctx context.Context, rt types.ResourceType, ns, name string, v interface{}) error {
	if rt == types.ResourceTypeDeletionOperation && s.refuse {
		return errors.New("store unavailable")
	}
	return s.TestStore.Create(ctx, rt, ns, name, v)
}

// With no operation open, the last step creates one, and a failure to keeps
// the record for another try.
func TestDeletionOps_KeepsTheRecordUntilAnOperationIsCreated(t *testing.T) {
	ctx := context.Background()
	st := &refuseOps{TestStore: setupStore(t), refuse: true}
	svc := tombstonedService("default", "web", 0, false)
	svc.Metadata.DeletionRequested = true
	require.NoError(t, st.CreateService(ctx, svc))
	r := reconcilerOver(st)
	require.Error(t, r.reconcileDeletion(ctx, svc))
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &types.Service{}))

	st.refuse = false
	require.NoError(t, r.reconcileDeletion(ctx, svc))
	var ops []types.DeletionOperation
	require.NoError(t, st.List(ctx, types.ResourceTypeDeletionOperation, "default", &ops))
	require.Len(t, ops, 1)
	require.True(t, ops[0].Requested)
	require.Equal(t, svc.ID, ops[0].ServiceID)
	require.Equal(t, types.DeletionOperationStatusCompleted, ops[0].Status)
}

// An operation left open for an earlier service of the same name is not this
// one's.
func TestDeletionOps_OnlyThisServicesOperations(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	putOp(t, st, types.DeletionOperation{ID: "this", ServiceID: "web"})
	putOp(t, st, types.DeletionOperation{ID: "older-server", ServiceID: ""})
	putOp(t, st, types.DeletionOperation{ID: "earlier", ServiceID: "former"})
	putOp(t, st, types.DeletionOperation{ID: "done", ServiceID: "web", Status: types.DeletionOperationStatusCompleted})
	putOp(t, st, types.DeletionOperation{ID: "other-name", ServiceID: "web", ServiceName: "api"})
	ops, err := reconcilerOver(st).UnfinishedDeletionOps(ctx, tombstonedService("default", "web", 0, false))
	require.NoError(t, err)
	var ids []string
	for _, op := range ops {
		ids = append(ids, op.ID)
	}
	require.ElementsMatch(t, []string{"this", "older-server"}, ids)
}

// A rollback matches the operation by the service's ID, which an older
// server's lacks.
func TestDeletionOps_AnOlderOperationGetsTheServiceID(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	svc := tombstonedService("default", "web", 0, false)
	svc.Metadata.DeletionRequested = true
	require.NoError(t, st.CreateService(ctx, svc))
	putOp(t, st, types.DeletionOperation{ID: "op"})
	r := reconcilerOver(st)
	require.NoError(t, r.reconcileDeletion(ctx, svc))
	op := getOp(t, st, "op")
	require.True(t, op.Requested)
	require.Equal(t, svc.ID, op.ServiceID)
}

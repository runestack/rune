package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func deletionRequested(t *testing.T, st store.Store) bool {
	t.Helper()
	var svc types.Service
	require.NoError(t, st.Get(context.Background(), types.ResourceTypeService, "default", "svc", &svc))
	return svc.Metadata.DeletionRequested
}

// An operator's delete that joins a release's teardown is remembered, on the
// service while it exists and on the operation after that.
func TestDeleteService_JoiningAReleasesTeardownIsRemembered(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	release := &types.DeletionRequest{Namespace: "default", Name: "svc", ByCast: true}
	operator := &types.DeletionRequest{Namespace: "default", Name: "svc"}

	first, err := controller.DeleteService(ctx, release)
	require.NoError(t, err)
	require.False(t, first.AlreadyDeleting)
	_, err = controller.DeleteService(ctx, release)
	require.NoError(t, err)
	require.False(t, deletionRequested(t, st), "the release asked twice, nobody else did")

	joined, err := controller.DeleteService(ctx, operator)
	require.NoError(t, err)
	require.True(t, joined.AlreadyDeleting)
	require.Equal(t, first.DeletionID, joined.DeletionID)
	require.True(t, deletionRequested(t, st))
	_, err = controller.DeleteService(ctx, release)
	require.NoError(t, err)
	require.True(t, deletionRequested(t, st), "the release asking again must not hide it")

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	require.NoError(t, controller.Start(runCtx))
	defer func() { _ = controller.Stop() }()
	require.Eventually(t, func() bool {
		op, err := controller.GetDeletionStatus(ctx, "default", first.DeletionID)
		return err == nil && op.Status == types.DeletionOperationStatusCompleted && op.Requested && op.ServiceID != ""
	}, 5*time.Second, 5*time.Millisecond)
	require.ErrorIs(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &types.Service{}), store.ErrNotFound)
}

func TestDeleteService_ADirectDeleteIsRequested(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
	require.NoError(t, err)
	require.True(t, deletionRequested(t, st))
}

func TestAbandonFinalizers_CountsAsAskingForTheDelete(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", ByCast: true})
	require.NoError(t, err)
	var svc types.Service
	require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "svc", &svc, func() error {
		svc.Metadata.Finalizers = []types.FinalizerType{types.FinalizerTypeVolumeCleanup}
		return nil
	}))
	_, err = controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", AbandonFinalizers: true})
	require.NoError(t, err)
	require.True(t, deletionRequested(t, st))
}

// slowOps ends the teardown before its operation is recorded.
type slowOps struct {
	*store.TestStore
	beforeCreate func()
	refuse       error
}

func (s *slowOps) Create(ctx context.Context, rt types.ResourceType, ns, name string, v interface{}) error {
	if rt == types.ResourceTypeDeletionOperation {
		if s.refuse != nil {
			return s.refuse
		}
		s.beforeCreate()
	}
	return s.TestStore.Create(ctx, rt, ns, name, v)
}

func TestDeleteService_AnOperationRecordedTooLateStillEnds(t *testing.T) {
	ctx := context.Background()
	st := &slowOps{TestStore: store.NewTestStore()}
	st.beforeCreate = func() {
		require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "svc"))
	}
	controller, err := NewController(st, instancectl.NewFakeController(), health.NewFakeController(), log.NewLogger())
	require.NoError(t, err)
	createTestService(ctx, t, st.TestStore, "svc")
	resp, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
	require.NoError(t, err)
	op, err := controller.GetDeletionStatus(ctx, "default", resp.DeletionID)
	require.NoError(t, err)
	require.Equal(t, types.DeletionOperationStatusCompleted, op.Status)
	require.True(t, op.Requested)
}

// Without an operation nothing would remember an operator's delete after the
// service is gone, so one that joins a cast's teardown must not succeed. A
// cast's own, or a first delete, loses nothing.
func TestDeleteService_AJoiningDeleteThatCannotBeRecordedFails(t *testing.T) {
	ctx := context.Background()
	st := &slowOps{TestStore: store.NewTestStore(), refuse: errors.New("disk is full")}
	controller, err := NewController(st, instancectl.NewFakeController(), health.NewFakeController(), log.NewLogger())
	require.NoError(t, err)
	createTestService(ctx, t, st.TestStore, "svc")
	for range 2 {
		_, err = controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", ByCast: true})
		require.NoError(t, err)
	}
	_, err = controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
	require.ErrorContains(t, err, "disk is full")
}

// The operation of an earlier delete says nothing about this one.
func TestDeleteService_ADeleteThatJoinsIgnoresFinishedOperations(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	require.NoError(t, st.Create(ctx, types.ResourceTypeDeletionOperation, "default", "a-earlier", &types.DeletionOperation{
		ID: "a-earlier", Namespace: "default", ServiceName: "svc", Status: types.DeletionOperationStatusCompleted}))
	first, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
	require.NoError(t, err)
	for range 10 { // the store lists in no particular order
		again, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
		require.NoError(t, err)
		require.Equal(t, first.DeletionID, again.DeletionID)
	}
}

// A delete that joins a teardown with no operation to follow reports what that
// teardown runs, not what it asked for itself.
func TestDeleteService_AJoinReportsTheRunningFinalizers(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	var svc types.Service
	require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "svc", &svc, func() error {
		now := time.Now()
		svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}}}
		svc.Metadata.DeletionTimestamp = &now
		svc.Metadata.Finalizers = []types.FinalizerType{types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup}
		return nil
	}))
	resp, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", KeepVolumes: true})
	require.NoError(t, err)
	require.True(t, resp.AlreadyDeleting)
	var got []types.FinalizerType
	for _, f := range resp.Finalizers {
		got = append(got, f.Type)
	}
	require.Equal(t, []types.FinalizerType{types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup, types.FinalizerTypeServiceDeregister}, got)
}

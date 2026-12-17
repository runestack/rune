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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// afterGetStore runs afterGet once, right after the next service read: a
// write that lands between DeleteService's read and its tombstone.
type afterGetStore struct {
	*store.TestStore
	afterGet func()
	// getErr, when set, fails service reads.
	getErr error
}

func (s *afterGetStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}) error {
	if s.getErr != nil && rt == types.ResourceTypeService {
		return s.getErr
	}
	err := s.TestStore.Get(ctx, rt, ns, name, target)
	if f := s.afterGet; f != nil && rt == types.ResourceTypeService {
		s.afterGet = nil
		f()
	}
	return err
}

var errNotRevisionOne = errors.New("not revision 1's service")

func ownedByRevisionOne(svc *types.Service) error {
	if svc.Metadata == nil || svc.Metadata.OwnedBy == nil || svc.Metadata.OwnedBy.Revision != 1 {
		return errNotRevisionOne
	}
	return nil
}

func setupPreconditionTest(t *testing.T) (context.Context, *afterGetStore, Controller) {
	t.Helper()
	ctx := context.Background()
	st := &afterGetStore{TestStore: store.NewTestStore()}
	controller, err := NewController(st, instancectl.NewFakeController(), health.NewFakeController(), log.NewLogger())
	require.NoError(t, err)
	svc := createTestService(ctx, t, st.TestStore, "svc")
	svc.Metadata.OwnedBy = &types.OwnedBy{Release: "app", Namespace: "default", Revision: 1}
	require.NoError(t, st.TestStore.Update(ctx, types.ResourceTypeService, "default", "svc", svc))
	return ctx, st, controller
}

func TestDeleteService_PreconditionChecksTheServiceAsItIsWhenMarked(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	st.afterGet = func() {
		var cur types.Service
		require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &cur))
		// TestStore.Get copies shallowly: replace the stamp, never edit it in
		// place, or the read DeleteService already made changes too.
		md := *cur.Metadata
		owner := *md.OwnedBy
		owner.Revision = 2
		md.OwnedBy = &owner
		cur.Metadata = &md
		require.NoError(t, st.TestStore.Update(ctx, types.ResourceTypeService, "default", "svc", &cur))
	}

	_, err := controller.DeleteService(ctx, &types.DeletionRequest{
		Namespace: "default", Name: "svc", Precondition: ownedByRevisionOne,
	})
	require.ErrorIs(t, err, errNotRevisionOne)

	var got types.Service
	require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &got))
	assert.Nil(t, got.Metadata.DeletionTimestamp, "a refused delete marked the service")
	var ops []types.DeletionOperation
	require.NoError(t, st.TestStore.List(ctx, types.ResourceTypeDeletionOperation, "default", &ops))
	assert.Empty(t, ops, "a refused delete recorded a deletion operation")
}

func TestDeleteService_PreconditionAccepts(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)

	_, err := controller.DeleteService(ctx, &types.DeletionRequest{
		Namespace: "default", Name: "svc", Precondition: ownedByRevisionOne,
	})
	require.NoError(t, err)
	var got types.Service
	require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &got))
	assert.NotNil(t, got.Metadata.DeletionTimestamp)
}

// A service already being deleted is a no-op success, and its precondition
// is not consulted.
func TestDeleteService_PreconditionSkippedForAServiceAlreadyBeingDeleted(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
	require.NoError(t, err)

	_, err = controller.DeleteService(ctx, &types.DeletionRequest{
		Namespace: "default", Name: "svc",
		Precondition: func(*types.Service) error { return errNotRevisionOne },
	})
	require.NoError(t, err)
	var got types.Service
	require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &got))
	assert.NotNil(t, got.Metadata.DeletionTimestamp, "the service is still being deleted")
}

// A delete that finds the service already being deleted started nothing, and
// says so, whether the tombstone was there when it read the service or landed
// between that read and its own write.
func TestDeleteService_ReportsATeardownAlreadyUnderWay(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		ctx, _, controller := setupPreconditionTest(t)
		resp, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
		require.NoError(t, err)
		assert.False(t, resp.AlreadyDeleting)
	})
	t.Run("tombstoned before the read", func(t *testing.T) {
		ctx, _, controller := setupPreconditionTest(t)
		_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
		require.NoError(t, err)
		resp, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
		require.NoError(t, err)
		assert.True(t, resp.AlreadyDeleting)
	})
	t.Run("tombstoned after the read", func(t *testing.T) {
		ctx, st, controller := setupPreconditionTest(t)
		st.afterGet = func() {
			var cur types.Service
			require.NoError(t, st.TestStore.Get(ctx, types.ResourceTypeService, "default", "svc", &cur))
			md := *cur.Metadata
			now := time.Now()
			md.DeletionTimestamp = &now
			cur.Metadata = &md
			require.NoError(t, st.TestStore.Update(ctx, types.ResourceTypeService, "default", "svc", &cur))
		}
		resp, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc"})
		require.NoError(t, err)
		assert.True(t, resp.AlreadyDeleting)
		_, err = controller.GetDeletionStatus(ctx, "default", resp.DeletionID)
		assert.NoError(t, err, "the returned deletion ID cannot be polled")
	})
}

// A read that fails is not a missing service: callers treat "not found" as
// the service being gone.
func TestDeleteService_AFailedReadIsNotNotFound(t *testing.T) {
	ctx, st, controller := setupPreconditionTest(t)
	st.getErr = errors.New("file with ID: 3 not found") // Badger's missing value-log file

	for _, ignore := range []bool{false, true} {
		_, err := controller.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "svc", IgnoreNotFound: ignore})
		require.Error(t, err)
		assert.NotErrorIs(t, err, store.ErrNotFound, "IgnoreNotFound=%v", ignore)
		assert.ErrorIs(t, err, st.getErr, "IgnoreNotFound=%v", ignore)
	}
}

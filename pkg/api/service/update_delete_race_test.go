package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// afterGet runs then once, right after a GetService returns: the gap between
// a handler's read and its write.
type afterGet struct {
	orchestrator.Orchestrator
	then func()
}

func (o *afterGet) GetService(ctx context.Context, ns, name string) (*types.Service, error) {
	svc, err := o.Orchestrator.GetService(ctx, ns, name)
	if then := o.then; then != nil {
		o.then = nil
		then()
	}
	return svc, err
}

// insideWrite runs then once, inside the next service write's transaction,
// after the record was read and before the write commits.
type insideWrite struct {
	*store.BadgerStore
	then func()
}

func (s *insideWrite) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	then := s.then
	if rt != types.ResourceTypeService || then == nil {
		return s.BadgerStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
	}
	s.then = nil
	return s.BadgerStore.UpdateFunc(ctx, rt, ns, name, target, func() error {
		if then != nil {
			run := then
			then = nil
			run()
		}
		return mutate()
	}, opts...)
}

// raceFixture is the API over the real orchestrator and a Badger store, so
// the delete and the update are the ones production runs.
func raceFixture(t *testing.T) (*ServiceService, *afterGet, *insideWrite) {
	t.Helper()
	bs := store.NewBadgerStore(log.NewTestLogger())
	require.NoError(t, bs.Open(t.TempDir()))
	t.Cleanup(func() { _ = bs.Close() })
	st := &insideWrite{BadgerStore: bs}
	real, err := orchestrator.NewOrchestrator(orchestrator.OrchestratorOptions{
		Store: st, Logger: log.NewTestLogger(), RunnerManager: manager.NewTestRunnerManager(nil),
	})
	require.NoError(t, err)
	orch := &afterGet{Orchestrator: real}
	require.NoError(t, orch.CreateService(context.Background(), &types.Service{
		ID: "svc-id", Name: "web", Namespace: "default", Image: "app:v1",
		Runtime: types.RuntimeTypeContainer, Status: types.ServiceStatusRunning,
	}))
	return NewServiceService(st, orch, nil, log.NewTestLogger()), orch, st
}

func deleteWeb(t *testing.T, orch orchestrator.Orchestrator) func() {
	return func() {
		_, err := orch.DeleteService(context.Background(), &types.DeletionRequest{Namespace: "default", Name: "web"})
		require.NoError(t, err)
	}
}

func updateWeb(svc *ServiceService) error {
	_, err := svc.UpdateService(context.Background(), &generated.UpdateServiceRequest{Service: &generated.Service{
		Name: "web", Namespace: "default", Image: "app:v2", Runtime: "container",
	}})
	return err
}

// An accepted delete must stand, wherever it lands in an update. The status
// matters as much as the deletion timestamp: the dataplane goes by it, and
// registers a service again when it stops being Deleted.
func TestUpdateService_NeverUndoesADelete(t *testing.T) {
	for _, tc := range []struct {
		name string
		land func(t *testing.T, orch *afterGet, st *insideWrite)
	}{
		{"delete before the update", func(t *testing.T, orch *afterGet, _ *insideWrite) { deleteWeb(t, orch)() }},
		{"delete between the read and the write", func(t *testing.T, orch *afterGet, _ *insideWrite) {
			orch.then = deleteWeb(t, orch.Orchestrator)
		}},
		{"delete inside the write", func(t *testing.T, orch *afterGet, st *insideWrite) {
			st.then = deleteWeb(t, orch.Orchestrator)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, orch, st := raceFixture(t)
			tc.land(t, orch, st)

			err := updateWeb(svc)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
			assert.ErrorContains(t, err, "being deleted")
			assert.Nil(t, orch.then, "the delete never landed")
			assert.Nil(t, st.then, "the delete never landed")

			got, err := orch.GetService(context.Background(), "default", "web")
			require.NoError(t, err)
			assert.NotNil(t, got.Metadata.DeletionTimestamp, "the update undid the delete")
			assert.Equal(t, []types.FinalizerType{types.FinalizerTypeInstanceCleanup}, got.Metadata.Finalizers)
			assert.Equal(t, types.ServiceStatusDeleted, got.Status)
			assert.Equal(t, "app:v1", got.Image)
		})
	}
}

// Any other writer's change landing in the same gap must survive too.
func TestUpdateService_KeepsAWriteThatLandedAfterItsRead(t *testing.T) {
	svc, orch, _ := raceFixture(t)
	orch.then = func() {
		_, _, err := orch.RestartService(context.Background(), "default", "web")
		require.NoError(t, err)
	}
	require.NoError(t, updateWeb(svc))

	got, err := orch.GetService(context.Background(), "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "app:v2", got.Image)
	assert.Equal(t, int64(3), got.Metadata.Generation, "restart and update each move it once")
	assert.Equal(t, int64(3), got.Metadata.TemplateGeneration)
}

// The delete can also finish in the gap, with or without a new service
// taking the name. Neither may be written over.
func TestUpdateService_NeverWritesOverAnotherRecord(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		recreate bool
		want     codes.Code
	}{{"gone", false, codes.NotFound}, {"recreated", true, codes.Aborted}} {
		t.Run(tc.name, func(t *testing.T) {
			svc, orch, st := raceFixture(t)
			orch.then = func() {
				require.NoError(t, st.Delete(ctx, types.ResourceTypeService, "default", "web"))
				if tc.recreate {
					require.NoError(t, orch.CreateService(ctx, &types.Service{
						ID: "new-id", Name: "web", Namespace: "default", Image: "app:v3"}))
				}
			}
			err := updateWeb(svc)
			assert.Equal(t, tc.want, status.Code(err), "%v", err)

			got, err := orch.GetService(ctx, "default", "web")
			if !tc.recreate {
				require.Error(t, err, "the update brought the service back")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "new-id", got.ID)
			assert.Equal(t, "app:v3", got.Image)
		})
	}
}

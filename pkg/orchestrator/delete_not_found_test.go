package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/service"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deleteStub is a service controller whose DeleteService is run.
type deleteStub struct {
	service.Controller
	run func(*types.DeletionRequest) (*types.DeletionResponse, error)
}

func (d deleteStub) DeleteService(_ context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	return d.run(req)
}

// Only a missing service becomes ErrServiceNotFound. Callers read that as
// the service being gone, so a refusal, a validation failure or a failed
// read must keep its own error, however it is worded.
func TestDeleteService_OnlyAMissingServiceIsNotFound(t *testing.T) {
	refusal := errors.New("owner not found")
	cases := []struct {
		name    string
		pre     func(*types.Service) error
		run     func(*types.DeletionRequest) (*types.DeletionResponse, error)
		missing bool
	}{
		{name: "missing", missing: true, run: func(*types.DeletionRequest) (*types.DeletionResponse, error) {
			return nil, fmt.Errorf("service %w: default/web", store.ErrNotFound)
		}},
		{name: "badger value log", run: func(*types.DeletionRequest) (*types.DeletionResponse, error) {
			return nil, errors.New("read service default/web for deletion: file with ID: 3 not found")
		}},
		{name: "refused", pre: func(*types.Service) error { return refusal },
			run: func(req *types.DeletionRequest) (*types.DeletionResponse, error) {
				return nil, req.Precondition(&types.Service{})
			}},
		{name: "invalid", run: func(*types.DeletionRequest) (*types.DeletionResponse, error) {
			return nil, types.NewValidationError("dependency not found")
		}},
		{name: "read failed", run: func(*types.DeletionRequest) (*types.DeletionResponse, error) {
			return nil, errors.New("read service default/web for deletion: disk failed")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := &orchestrator{serviceController: deleteStub{run: tc.run}}
			_, err := o.DeleteService(context.Background(), &types.DeletionRequest{
				Namespace: "default", Name: "web", Precondition: tc.pre})
			assert.Error(t, err)
			assert.Equal(t, tc.missing, errors.Is(err, ErrServiceNotFound), "%v", err)
		})
	}
}

// failingUpdateStore fails every UpdateFunc with failure.
type failingUpdateStore struct {
	*store.TestStore
	failure error
}

func (s failingUpdateStore) UpdateFunc(context.Context, types.ResourceType, string, string, interface{}, func() error, ...store.UpdateOption) error {
	return s.failure
}

// Callers answer ErrServiceNotFound from an update by creating the service,
// so a store failure worded "not found" must not become it.
func TestUpdateServiceFunc_OnlyAMissingServiceIsNotFound(t *testing.T) {
	ctx := context.Background()
	noop := func(*types.Service) error { return nil }

	o := &orchestrator{store: store.NewTestStore()}
	assert.ErrorIs(t, o.UpdateServiceFunc(ctx, "default", "web", noop), ErrServiceNotFound)

	failure := errors.New("file with ID: 3 not found")
	o = &orchestrator{store: failingUpdateStore{TestStore: store.NewTestStore(), failure: failure}}
	err := o.UpdateServiceFunc(ctx, "default", "web", noop)
	assert.ErrorIs(t, err, failure)
	assert.NotErrorIs(t, err, ErrServiceNotFound)
}

// The real controller's missing service reaches callers as ErrServiceNotFound.
func TestDeleteService_AMissingServiceIsNotFoundEndToEnd(t *testing.T) {
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	o, err := NewOrchestrator(OrchestratorOptions{
		Store:         st,
		Logger:        log.NewTestLogger(),
		RunnerManager: manager.NewTestRunnerManager(nil),
	})
	require.NoError(t, err)
	for _, ignore := range []bool{false, true} {
		_, err := o.DeleteService(context.Background(), &types.DeletionRequest{
			Namespace: "default", Name: "missing", IgnoreNotFound: ignore})
		assert.ErrorIs(t, err, ErrServiceNotFound, "IgnoreNotFound=%v", ignore)
	}
}

// A delete that a release rollback lifts ends as failed, so a client following
// it is not told the service is gone, nor left waiting.
func TestUpdateServiceFunc_LiftingADeleteEndsItsOperation(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	o, err := NewOrchestrator(OrchestratorOptions{
		Store:         st,
		Logger:        log.NewTestLogger(),
		RunnerManager: manager.NewTestRunnerManager(nil),
	})
	require.NoError(t, err)
	require.NoError(t, o.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default", Image: "img"}))
	resp, err := o.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "web", ByRelease: true})
	require.NoError(t, err)

	update := func(mutate func(*types.ServiceMetadata)) types.DeletionOperationStatus {
		require.NoError(t, o.UpdateServiceFunc(ctx, "default", "web", func(svc *types.Service) error {
			md := *svc.Metadata
			mutate(&md)
			svc.Metadata = &md
			return nil
		}))
		op, err := o.GetDeletionStatus(ctx, "default", resp.DeletionID)
		require.NoError(t, err)
		return op.Status
	}
	require.False(t, update(func(md *types.ServiceMetadata) { md.ObservedGeneration++ }).Finished())
	require.Equal(t, types.DeletionOperationStatusFailed, update(func(md *types.ServiceMetadata) {
		md.DeletionTimestamp, md.Finalizers = nil, nil
	}))
}

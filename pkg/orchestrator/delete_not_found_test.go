package orchestrator

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/orchestrator/service"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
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
			return nil, errors.New("service not found: resource service/default/web not found")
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

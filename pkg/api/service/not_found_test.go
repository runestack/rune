package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// readFailOrchestrator fails every service read with failure.
type readFailOrchestrator struct {
	*orchestrator.FakeOrchestrator
	failure error
}

func (o readFailOrchestrator) GetService(context.Context, string, string) (*types.Service, error) {
	return nil, fmt.Errorf("failed to get service: %w", o.failure)
}

func (o readFailOrchestrator) DeleteService(context.Context, *types.DeletionRequest) (*types.DeletionResponse, error) {
	return nil, fmt.Errorf("read service default/web for deletion: %w", o.failure)
}

// missingOrchestrator reports every service missing, as the real one does.
type missingOrchestrator struct{ *orchestrator.FakeOrchestrator }

func (missingOrchestrator) DeleteService(_ context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	return nil, fmt.Errorf("%w: %s/%s", orchestrator.ErrServiceNotFound, req.Namespace, req.Name)
}

// Only a missing service answers NotFound. A store failure worded "not found",
// as Badger words a missing value-log file, must not: the CLI's
// --ignore-not-found would report a service it failed to read as ignored.
func TestServiceService_OnlyAMissingServiceIsNotFound(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(*ServiceService) error{
		"get": func(s *ServiceService) error {
			_, err := s.GetService(ctx, &generated.GetServiceRequest{Name: "web"})
			return err
		},
		"delete": func(s *ServiceService) error {
			_, err := s.DeleteService(ctx, &generated.DeleteServiceRequest{Name: "web"})
			return err
		},
		// Skips the read: the delete's own error decides.
		"delete ignoring not found": func(s *ServiceService) error {
			_, err := s.DeleteService(ctx, &generated.DeleteServiceRequest{Name: "web", IgnoreNotFound: true})
			return err
		},
	}
	missing := NewServiceService(store.NewTestStore(), missingOrchestrator{orchestrator.NewFakeOrchestrator()}, nil, log.NewTestLogger())
	failing := NewServiceService(store.NewTestStore(), readFailOrchestrator{
		FakeOrchestrator: orchestrator.NewFakeOrchestrator(),
		failure:          errors.New("file with ID: 3 not found"),
	}, nil, log.NewTestLogger())
	for name, call := range calls {
		assert.Equal(t, codes.NotFound, status.Code(call(missing)), "%s of a missing service", name)
		assert.Equal(t, codes.Internal, status.Code(call(failing)), "%s of a service that failed to read", name)
	}
}

// A missing configmap answers NotFound, so the CLI's --ignore-not-found can
// tell it from a failed delete.
func TestConfigmapService_DeleteOfAMissingConfigmapIsNotFound(t *testing.T) {
	svc := NewConfigmapService(store.NewTestStore(), log.NewTestLogger())
	_, err := svc.DeleteConfigmap(context.Background(), &generated.DeleteConfigmapRequest{Namespace: "default", Name: "c"})
	assert.Equal(t, codes.NotFound, status.Code(err), "%v", err)
}

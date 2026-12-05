package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func castRequest(t *testing.T, payloads *generated.RenderedPayloads) *generated.CastRequest {
	t.Helper()
	return &generated.CastRequest{Spec: &generated.ReleaseSpec{Name: "app", Namespace: "default", Payloads: payloads}}
}

func servicePayload(t *testing.T, svc *types.Service) string {
	t.Helper()
	raw, err := json.Marshal(svc)
	require.NoError(t, err)
	return string(raw)
}

// Validation runs before planning, so these never reach the controller.
func TestCast_RefusesInvalidPayloadsWithInvalidArgument(t *testing.T) {
	ctx := context.Background()
	s := &ReleaseService{logger: log.GetDefaultLogger()}

	withProcess := &types.Service{Name: "web", Namespace: "default", Image: "nginx:1",
		Process: &types.ProcessSpec{Command: "/bin/sh"}}
	_, err := s.Cast(ctx, castRequest(t, &generated.RenderedPayloads{
		Services: map[string]string{"service/default/web": servicePayload(t, withProcess)},
	}))
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "process: %v", err)

	noImage := &types.Service{Name: "web", Namespace: "default"}
	_, err = s.Cast(ctx, castRequest(t, &generated.RenderedPayloads{
		Services: map[string]string{"service/default/web": servicePayload(t, noImage)},
	}))
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "invalid spec: %v", err)

}

func TestCreateService_RefusesReservedLabels(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	_, err := svc.CreateService(ctx, &generated.CreateServiceRequest{
		Service:         &generated.Service{Name: "web", Namespace: "default", Image: "nginx:1", Labels: map[string]string{"rune.io/role": "edge"}},
		EnsureNamespace: true,
	})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "got %v", err)
}

// A service stored with a reserved label before the rule existed keeps
// working: an update that leaves the label as it is succeeds.
func TestUpdateService_KeepsAStoredReservedLabel(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1, Labels: map[string]string{"rune.io/role": "edge"}}))

	_, err := svc.UpdateService(ctx, &generated.UpdateServiceRequest{Service: &generated.Service{
		Name: "web", Namespace: "default", Image: "nginx:2", Scale: 1, Labels: map[string]string{"rune.io/role": "edge"},
	}})
	require.NoError(t, err)

	_, err = svc.UpdateService(ctx, &generated.UpdateServiceRequest{Service: &generated.Service{
		Name: "web", Namespace: "default", Image: "nginx:2", Scale: 1, Labels: map[string]string{"rune.io/role": "core"},
	}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "changing it is refused: %v", err)
}

// CreateService on a service that already exists falls back to an update, so
// it leaves a stored reserved label alone as UpdateService does.
func TestCreateService_OnAnExistingServiceKeepsAStoredReservedLabel(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1, Labels: map[string]string{"rune.io/role": "edge"}}))

	_, err := svc.CreateService(ctx, &generated.CreateServiceRequest{
		Service:         &generated.Service{Name: "web", Namespace: "default", Image: "nginx:2", Scale: 1, Labels: map[string]string{"rune.io/role": "edge"}},
		EnsureNamespace: true,
	})
	assert.NotEqual(t, codes.InvalidArgument, status.Code(err), "the stored label is not new: %v", err)
}

package service

import (
	"context"
	"encoding/json"
	"net"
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

// recordingVIPs hands every service ID its own address, as the real
// allocator does, and records which IDs asked.
type recordingVIPs struct{ ids []string }

func (r *recordingVIPs) Allocate(_ context.Context, serviceID string) (net.IP, error) {
	r.ids = append(r.ids, serviceID)
	return net.IPv4(10, 0, 0, byte(len(r.ids))), nil
}

// An API create naming another service's ID must not get that service's
// identity: the allocator is idempotent per ID, so it would hand back the
// victim's VIP.
func TestCreateService_MintsTheIDServerSide(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	vips := &recordingVIPs{}
	svc.SetVIPAllocator(vips)
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "victim-id", Name: "victim", Namespace: "other", Image: "nginx:1"}))

	resp, err := svc.CreateService(ctx, &generated.CreateServiceRequest{
		Service: &generated.Service{Id: "victim-id", Name: "web", Namespace: "default", Image: "nginx:1",
			Discovery: &generated.ServiceDiscovery{Vip: "10.9.9.9"}},
		EnsureNamespace: true,
	})
	require.NoError(t, err)
	assert.NotEqual(t, "victim-id", resp.Service.Id)
	assert.Equal(t, []string{resp.Service.Id}, vips.ids, "the VIP is allocated for the minted ID only")
	assert.NotEqual(t, "10.9.9.9", resp.Service.Discovery.GetVip())

	// Without an allocator nothing overwrites the VIP, so the create must
	// drop the client's.
	bare := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	resp, err = bare.CreateService(ctx, &generated.CreateServiceRequest{
		Service: &generated.Service{Name: "api", Namespace: "default", Image: "nginx:1",
			Discovery: &generated.ServiceDiscovery{Vip: "10.9.9.9", Mode: "load-balanced"}},
		EnsureNamespace: true,
	})
	require.NoError(t, err)
	assert.Empty(t, resp.Service.Discovery.GetVip())
}

func TestCreateService_ValidatesTheService(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	vips := &recordingVIPs{}
	svc.SetVIPAllocator(vips)

	_, err := svc.CreateService(ctx, &generated.CreateServiceRequest{
		Service:         &generated.Service{Name: "web", Namespace: "default"},
		EnsureNamespace: true,
	})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "no image: %v", err)
	assert.Empty(t, vips.ids, "a refused service holds no VIP")
	_, err = fake.GetService(ctx, "default", "web")
	assert.Error(t, err, "nothing was stored")
}

// The RPC interceptor checks CreateService for services:create only, so a
// create of a name that exists must not become an update: a create-only
// caller would overwrite a service it may not change. Nor may it allocate a
// VIP for a throwaway ID, which nothing releases.
func TestCreateService_RefusesAnExistingService(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	vips := &recordingVIPs{}
	svc.SetVIPAllocator(vips)
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1}))

	_, err := svc.CreateService(ctx, &generated.CreateServiceRequest{
		Service:         &generated.Service{Name: "web", Namespace: "default", Image: "evil:1", Scale: 1},
		EnsureNamespace: true,
	})
	assert.Equal(t, codes.AlreadyExists, status.Code(err), "got %v", err)
	got, err := fake.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "nginx:1", got.Image)
	assert.Empty(t, vips.ids)
}

func TestUpdateService_IgnoresAClientsObservedState(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1, StatusReason: "stored", Instances: []types.Instance{{ID: "stored-instance"}}}))

	_, err := svc.UpdateService(ctx, &generated.UpdateServiceRequest{Service: &generated.Service{
		Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1, StatusReason: "forged",
		Instances: []*generated.Instance{{Id: "forged-instance"}},
	}})
	require.NoError(t, err)
	got, err := fake.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "stored", got.StatusReason)
	require.Len(t, got.Instances, 1)
	assert.Equal(t, "stored-instance", got.Instances[0].ID)
}

// A record stored before IDs were required gets one minted on update, as a
// cast does, rather than staying ID-less.
func TestUpdateService_MintsAnIDOverAnIDlessRecord(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	require.NoError(t, fake.CreateService(ctx, &types.Service{Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1}))

	resp, err := svc.UpdateService(ctx, &generated.UpdateServiceRequest{Service: &generated.Service{
		Id: "client-id", Name: "web", Namespace: "default", Image: "nginx:2", Scale: 1,
	}})
	require.NoError(t, err)
	assert.NotEmpty(t, resp.Service.Id)
	assert.NotEqual(t, "client-id", resp.Service.Id)
}

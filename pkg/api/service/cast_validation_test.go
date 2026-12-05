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

// A create of a name that exists is an update. It must not allocate a VIP
// for a throwaway ID: nothing releases one.
func TestCreateService_OnAnExistingServiceAllocatesNoVIP(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	vips := &recordingVIPs{}
	svc.SetVIPAllocator(vips)
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1, Discovery: &types.ServiceDiscovery{VIP: "10.0.0.7"}}))

	resp, err := svc.CreateService(ctx, &generated.CreateServiceRequest{
		Service:         &generated.Service{Name: "web", Namespace: "default", Image: "nginx:2", Scale: 1},
		EnsureNamespace: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "web-id", resp.Service.Id)
	assert.Empty(t, vips.ids)
}

func TestUpdateService_IgnoresAClientsObservedState(t *testing.T) {
	ctx := context.Background()
	fake := orchestrator.NewFakeOrchestrator()
	svc := NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	require.NoError(t, fake.CreateService(ctx, &types.Service{ID: "web-id", Name: "web", Namespace: "default",
		Image: "nginx:1", Scale: 1, StatusReason: "stored"}))

	_, err := svc.UpdateService(ctx, &generated.UpdateServiceRequest{Service: &generated.Service{
		Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1, StatusReason: "forged",
	}})
	require.NoError(t, err)
	got, err := fake.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "stored", got.StatusReason)
}

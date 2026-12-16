package service

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type oneVIP struct{}

func (oneVIP) Allocate(context.Context, string) (net.IP, error) { return net.ParseIP("10.42.0.7"), nil }

// State the server owns survives an update that says nothing about it, or
// claims otherwise. The record has no VIP, so the update fills one in.
func TestUpdateService_CarriesServerOwnedState(t *testing.T) {
	ctx := context.Background()
	svc, orch, _ := raceFixture(t)
	svc.SetVIPAllocator(oneVIP{})
	owner := &types.OwnedBy{Release: "app", Namespace: "default", Revision: 4}
	started := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	require.NoError(t, orch.UpdateServiceFunc(ctx, "default", "web", func(s *types.Service) error {
		s.StatusReason, s.StatusMessage = "Because", "detail"
		s.Update = &types.UpdateStatus{TemplateGeneration: 1, StartedAt: started}
		s.Metadata.OwnedBy = owner
		s.Metadata.ObservedGeneration = 1
		s.Metadata.LastNonZeroScale = 6
		return nil
	}))

	// The stored spec, unchanged.
	_, err := svc.UpdateService(ctx, &generated.UpdateServiceRequest{Service: &generated.Service{
		Id: "theirs", Name: "web", Namespace: "default", Image: "app:v1", Runtime: "container",
	}})
	require.NoError(t, err)

	got, err := orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	assert.Equal(t, "svc-id", got.ID)
	assert.Equal(t, types.ServiceStatusRunning, got.Status)
	assert.Equal(t, "Because", got.StatusReason)
	assert.Equal(t, "detail", got.StatusMessage)
	require.NotNil(t, got.Update)
	assert.True(t, got.Update.StartedAt.Equal(started))
	assert.Equal(t, owner, got.Metadata.OwnedBy)
	assert.Equal(t, int64(1), got.Metadata.Generation)
	assert.Equal(t, int64(1), got.Metadata.ObservedGeneration)
	assert.Equal(t, 6, got.Metadata.LastNonZeroScale)
	require.NotNil(t, got.Discovery)
	assert.Equal(t, "10.42.0.7", got.Discovery.VIP)
}

type denyEverything struct{}

func (denyEverything) Authorize(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

func TestUpdateService_AdmissionDenialIsPermissionDenied(t *testing.T) {
	svc, orch, _ := raceFixture(t)
	orch.Orchestrator.(interface{ SetAdmission(*authz.Gate) }).SetAdmission(authz.NewGate(denyEverything{}))
	_, err := svc.UpdateService(authctx.WithSubject(context.Background(), "ci"), &generated.UpdateServiceRequest{
		Service: &generated.Service{Name: "web", Namespace: "default", Image: "app:v2", Runtime: "container",
			SecurityContext: &generated.SecurityContext{Privileged: true}},
	})
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
}

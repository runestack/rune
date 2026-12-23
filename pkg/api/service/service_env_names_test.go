package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestServiceEnvNames(t *testing.T) {
	ctx := context.Background()
	named := func(names ...string) *generated.Service {
		svc := generationTestService()
		svc.EnvFrom, svc.NetworkPolicy = nil, nil
		for _, n := range names {
			svc.Env[n] = "hunter2value"
		}
		return client.ServiceToProto(svc)
	}
	setup := func(t *testing.T, stored ...string) *ServiceService {
		fake := orchestrator.NewFakeOrchestrator()
		svc := generationTestService()
		svc.EnvFrom, svc.NetworkPolicy = nil, nil
		for _, n := range stored {
			svc.Env[n] = "hunter2value"
		}
		require.NoError(t, fake.CreateService(ctx, svc))
		return NewServiceService(store.NewTestStore(), fake, nil, log.NewTestLogger())
	}
	refused := func(t *testing.T, err error) {
		t.Helper()
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		assert.ErrorContains(t, err, "env: a variable")
		assert.NotContains(t, err.Error(), "hunter2value")
	}

	t.Run("create", func(t *testing.T) {
		s := NewServiceService(store.NewTestStore(), orchestrator.NewFakeOrchestrator(), nil, log.NewTestLogger())
		_, err := s.CreateService(ctx, &generated.CreateServiceRequest{Service: named("")})
		refused(t, err)
	})
	t.Run("update adds one", func(t *testing.T) {
		_, err := setup(t).UpdateService(ctx, &generated.UpdateServiceRequest{Service: named("")})
		refused(t, err)
	})
	t.Run("update adds one to an init step", func(t *testing.T) {
		next := named()
		next.InitSteps[0].Env = map[string]string{"": "hunter2value"}
		_, err := setup(t).UpdateService(ctx, &generated.UpdateServiceRequest{Service: next})
		refused(t, err)
	})
	t.Run("a stored one can be updated, fixed and scaled down", func(t *testing.T) {
		s := setup(t, "")
		next := named("")
		next.Labels["team"] = "b"
		_, err := s.UpdateService(ctx, &generated.UpdateServiceRequest{Service: next})
		require.NoError(t, err)
		_, err = s.ScaleService(ctx, &generated.ScaleServiceRequest{Name: "api", Namespace: types.DefaultNamespace, Scale: 0})
		require.NoError(t, err)
		_, err = s.UpdateService(ctx, &generated.UpdateServiceRequest{Service: named()})
		require.NoError(t, err)
	})
}

func TestCast_RollbackKeepsAnUnusableEnvName(t *testing.T) {
	ctx := context.Background()
	st, fake := store.NewTestStore(), orchestrator.NewFakeOrchestrator()
	s := NewReleaseService(releasectl.NewController(fake, st, log.NewTestLogger()), st, log.NewTestLogger())
	req := webCastRequest(t, true)
	req.Spec.Payloads.Services["service/default/web"] = servicePayload(t,
		&types.Service{Name: "web", Namespace: "default", Image: "nginx:1", Env: map[string]string{"A=B": "hunter2value"}})

	_, err := s.Cast(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	assert.NotContains(t, err.Error(), "hunter2value")
	req.Spec.RollbackOf = 1
	_, err = s.Cast(ctx, req)
	require.NoError(t, err)
}

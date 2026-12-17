package server

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWithWarnings_ReachesTheHealthService(t *testing.T) {
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	s, err := New(WithStore(st), WithLogger(log.NewTestLogger()), WithOrchestrator(orchestrator.NewFakeOrchestrator()),
		WithWarnings(func() []types.Warning { return []types.Warning{{Code: "x", Message: "something"}} }))
	require.NoError(t, err)
	require.NoError(t, s.Prepare())

	resp, err := s.healthService.GetHealth(context.Background(), &generated.GetHealthRequest{ComponentType: "warnings"})
	require.NoError(t, err)
	require.Len(t, resp.Warnings, 1)
	require.Equal(t, "x", resp.Warnings[0].Code)
}

func TestWarnings_NeedTheRightForTheWholeServer(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	for subject, namespace := range map[string]string{"one": "prod", "all": "*"} {
		require.NoError(t, st.Create(ctx, types.ResourceTypePolicy, "system", subject, &types.Policy{
			ID: subject, Name: subject, Rules: []types.PolicyRule{{Resource: "health", Verbs: []string{"get"}, Namespace: namespace}},
		}))
		require.NoError(t, st.Create(ctx, types.ResourceTypeUser, "system", subject, &types.User{Name: subject, ID: subject, Policies: []string{subject}}))
	}
	s, err := New(WithAuth(nil), WithStore(st), WithLogger(log.NewTestLogger()))
	require.NoError(t, err)

	ask := func(subject, componentType, namespace string) codes.Code {
		_, err := s.rbacUnaryInterceptor()(
			context.WithValue(ctx, authCtxKey, &AuthInfo{SubjectID: subject}),
			&generated.GetHealthRequest{ComponentType: componentType, Namespace: namespace},
			&grpc.UnaryServerInfo{FullMethod: "/rune.api.HealthService/GetHealth"},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
		return status.Code(err)
	}
	require.Equal(t, codes.OK, ask("one", "service", "prod"))
	require.Equal(t, codes.PermissionDenied, ask("one", "warnings", "prod"))
	require.Equal(t, codes.PermissionDenied, ask("one", "warnings", ""))
	require.Equal(t, codes.OK, ask("all", "warnings", ""))
}

// The whole-server health components (node, runner, store, gpu, api-server,
// default) return data that ignores the namespace, so a grant on a single
// namespace must not read them even when the request names that namespace.
// Only service and instance health stay namespace-scoped.
func TestHealth_WholeServerComponentsNeedServerWideGrant(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	for subject, namespace := range map[string]string{"one": "prod", "all": "*"} {
		require.NoError(t, st.Create(ctx, types.ResourceTypePolicy, "system", subject, &types.Policy{
			ID: subject, Name: subject, Rules: []types.PolicyRule{{Resource: "health", Verbs: []string{"get"}, Namespace: namespace}},
		}))
		require.NoError(t, st.Create(ctx, types.ResourceTypeUser, "system", subject, &types.User{Name: subject, ID: subject, Policies: []string{subject}}))
	}
	s, err := New(WithAuth(nil), WithStore(st), WithLogger(log.NewTestLogger()))
	require.NoError(t, err)

	ask := func(subject, componentType, namespace string) codes.Code {
		_, err := s.rbacUnaryInterceptor()(
			context.WithValue(ctx, authCtxKey, &AuthInfo{SubjectID: subject}),
			&generated.GetHealthRequest{ComponentType: componentType, Namespace: namespace},
			&grpc.UnaryServerInfo{FullMethod: "/rune.api.HealthService/GetHealth"},
			func(context.Context, interface{}) (interface{}, error) { return nil, nil })
		return status.Code(err)
	}

	// A single-namespace grant naming its own namespace is still refused the
	// whole-server components.
	for _, ct := range []string{"node", "runner", "store", "gpu", "api-server", ""} {
		require.Equalf(t, codes.PermissionDenied, ask("one", ct, "prod"),
			"component %q must need a server-wide grant", ct)
	}
	// Namespace-scoped health stays available to the namespace grant.
	require.Equal(t, codes.OK, ask("one", "service", "prod"))
	require.Equal(t, codes.OK, ask("one", "instance", "prod"))
	// A server-wide grant reads the whole-server components.
	require.Equal(t, codes.OK, ask("all", "node", ""))
	require.Equal(t, codes.OK, ask("all", "store", ""))
}

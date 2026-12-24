package server

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestServer_WhoMayUseNamespaces(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, SeedBuiltinPolicies(ctx, st))
	require.NoError(t, repos.NewNamespaceRepo(st).Create(ctx, &types.Namespace{Name: "team-a"}))
	conn := startWithAuth(t, st)

	rule := func(resource, verbs, namespace string) []types.PolicyRule {
		return []types.PolicyRule{{Resource: resource, Verbs: strings.Fields(verbs), Namespace: namespace}}
	}
	for policy, tc := range map[string]struct {
		rules   []types.PolicyRule // none for a built-in policy
		allowed string
	}{
		"root":      {allowed: "get list watch create delete"},
		"admin":     {allowed: "get list watch create delete"},
		"readwrite": {allowed: "get list watch"},
		"readonly":  {allowed: "get list watch"},
		"cast":      {allowed: ""},

		"read-everything":     {rule("*", "get list watch", "*"), "get list watch"},
		"only-get":            {rule("*", "get", "*"), "get"},
		"only-list":           {rule("*", "list", "*"), "list"},
		"only-watch":          {rule("*", "watch", "*"), "watch"},
		"only-namespaces":     {rule("namespaces", "*", "*"), ""},
		"other-resource":      {rule("services", "*", "*"), ""},
		"one-namespace":       {rule("*", "*", "team-a"), ""},
		"one-namespace-named": {rule("namespaces", "get list watch", "team-a"), ""},
		// What `rune admin service create -n team-b -p cast` stores.
		"one-namespace-cast": {append(rule("services", "get list create update scale", "team-b"),
			rule("namespaces", "get list create", "*")...), ""},
	} {
		t.Run(policy, func(t *testing.T) {
			if tc.rules != nil {
				require.NoError(t, repos.NewPolicyRepo(st).Create(ctx, &types.Policy{Name: policy, Rules: tc.rules}))
			}
			require.NoError(t, st.Create(ctx, types.ResourceTypeUser, "system", policy,
				&types.User{Name: policy, ID: policy, Policies: []string{policy}}))
			_, token, err := repos.NewTokenRepo(st).IssueStatic(ctx, policy, policy, "user", "", 0)
			require.NoError(t, err)

			var allowed []string
			for _, call := range namespaceCalls(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token), conn, "new-"+policy) {
				answer, err := call.do()
				if err == nil {
					allowed = append(allowed, call.verb)
					continue
				}
				require.Equal(t, codes.PermissionDenied, status.Code(err), "%s: %v", call.verb, err)
				require.Empty(t, answer, call.verb)
				require.NotContains(t, err.Error(), "team-a", call.verb)
			}
			require.Equal(t, tc.allowed, strings.Join(allowed, " "))
		})
	}
}

type namespaceCall struct {
	verb string
	do   func() (names []string, err error)
}

func namespaceCalls(ctx context.Context, conn *grpc.ClientConn, newName string) []namespaceCall {
	c := generated.NewNamespaceServiceClient(conn)
	return []namespaceCall{
		{"get", func() ([]string, error) {
			resp, err := c.GetNamespace(ctx, &generated.GetNamespaceRequest{Name: "team-a"})
			return namesOf(resp.GetNamespace()), err
		}},
		{"list", func() ([]string, error) {
			resp, err := c.ListNamespaces(ctx, &generated.ListNamespacesRequest{})
			return namesOf(resp.GetNamespaces()...), err
		}},
		{"watch", func() ([]string, error) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			stream, err := c.WatchNamespaces(ctx, &generated.WatchNamespacesRequest{})
			if err != nil {
				return nil, err
			}
			resp, err := stream.Recv()
			return namesOf(resp.GetNamespace()), err
		}},
		{"create", func() ([]string, error) {
			_, err := c.CreateNamespace(ctx, &generated.CreateNamespaceRequest{Namespace: &generated.Namespace{Name: newName}})
			return nil, err
		}},
		{"delete", func() ([]string, error) {
			_, err := c.DeleteNamespace(ctx, &generated.DeleteNamespaceRequest{Name: newName})
			return nil, err
		}},
	}
}

func namesOf(namespaces ...*generated.Namespace) []string {
	var names []string
	for _, ns := range namespaces {
		if ns != nil {
			names = append(names, ns.Name)
		}
	}
	return names
}

func startWithAuth(t *testing.T, st store.Store) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())
	s, err := New(WithAuth(nil), WithStore(st), WithLogger(log.NewTestLogger()), WithGRPCAddr(addr),
		WithOrchestrator(orchestrator.NewFakeOrchestrator()))
	require.NoError(t, err)
	require.NoError(t, s.Start(wiring.Node{}))
	t.Cleanup(func() { _ = s.Stop() })
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

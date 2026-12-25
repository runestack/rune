package server

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/dgraph-io/badger/v4"
	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

// A token that may read everything but secrets must not find one in why an
// instance failed to start, whatever the runtime puts in its error.
func TestReadonlyToken_SeesNoSecretInFailedInstance(t *testing.T) {
	const secret = "hunter2&value"
	const keyFile = `{"token_uri": "https://hunter2.example/token?a&b"}`
	ctx := context.Background()
	logger := log.NewTestLogger()
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		SecretEncryptionEnabled: true, KEKBytes: []byte("0123456789abcdef0123456789abcdef"),
		SecretLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	require.NoError(t, SeedBuiltinPolicies(ctx, st))
	require.NoError(t, repos.NewSecretRepo(st).CreateRef(ctx, types.FormatRef(types.ResourceTypeSecret, "default", "s"),
		&types.Secret{ID: "s", Name: "s", Namespace: "default", Data: map[string]string{"pw": secret, "key": keyFile}}))
	require.NoError(t, st.Create(ctx, types.ResourceTypeUser, "system", "reader",
		&types.User{ID: "reader", Name: "reader", Policies: []string{"readonly"}}))
	_, token, err := repos.NewTokenRepo(st).IssueStatic(ctx, "reader-tok", "reader", "user", "", 0)
	require.NoError(t, err)

	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	eventLog, err := events.NewRecorder(db, logger, events.Options{})
	require.NoError(t, err)

	failing := runner.NewTestRunner()
	failing.ErrorToReturn = errors.New("invalid environment variable: =" + secret +
		`, {"pw":"hunter2\u0026value"}, Post "https://hunter2.example/token?a&b"`)
	mgr := manager.NewTestRunnerManager(nil)
	mgr.SetDockerRunner(failing)
	mgr.SetProcessRunner(failing)
	_, err = instance.NewController(st, mgr, logger, instance.WithEventLog(eventLog)).CreateInstance(ctx, &types.Service{
		ID: "web", Name: "web", Namespace: "default", Image: "i", Runtime: "container",
		Env: map[string]string{"PASSWORD": "{{secret:s/pw}}", "KEY": "{{secret:s/key}}"},
	}, "web-0", 0)
	require.Error(t, err)

	s, err := New(WithAuth(nil), WithStore(st), WithLogger(logger))
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.UnaryInterceptor(grpc_middleware.ChainUnaryServer(s.authUnaryInterceptor(), s.rbacUnaryInterceptor())))
	generated.RegisterInstanceServiceServer(srv, service.NewInstanceService(st, mgr, logger))
	generated.RegisterEventServiceServer(srv, service.NewEventService(eventLog, logger))
	generated.RegisterSecretServiceServer(srv, service.NewSecretService(st, logger))
	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	asReader := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)

	_, err = generated.NewSecretServiceClient(conn).RevealSecret(asReader, &generated.RevealSecretRequest{Name: "s", Namespace: "default"})
	require.ErrorContains(t, err, "PermissionDenied", "the token must not be able to read secrets")

	instances, err := generated.NewInstanceServiceClient(conn).ListInstances(asReader, &generated.ListInstancesRequest{Namespace: "default"})
	require.NoError(t, err)
	require.Len(t, instances.Instances, 1)
	require.Contains(t, instances.Instances[0].StatusMessage, "invalid environment variable: =***")
	require.NotContains(t, instances.String(), "hunter2")

	evs, err := generated.NewEventServiceClient(conn).ListEvents(asReader, &generated.ListEventsRequest{Namespace: "default"})
	require.NoError(t, err)
	require.Contains(t, evs.String(), "invalid environment variable: =***")
	require.NotContains(t, evs.String(), "hunter2")

	// Whoever may list instances may read this too, so it must say the same.
	failures, err := generated.NewEventServiceClient(conn).ListInstanceFailures(asReader, &generated.ListInstanceFailuresRequest{Namespace: "default"})
	require.NoError(t, err)
	require.Len(t, failures.Events, 1)
	require.Equal(t, instances.Instances[0].StatusMessage, failures.Events[0].Message)
	require.Equal(t, instances.Instances[0].FailureReason, failures.Events[0].Reason)
}

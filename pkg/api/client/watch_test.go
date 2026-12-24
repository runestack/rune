package client_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// A watch must outlive the timeout of a single call.
const callTimeout = 300 * time.Millisecond

func watchedServer(t *testing.T) (*client.Client, store.Store, *grpc.Server) {
	t.Helper()
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	logger := log.NewTestLogger()
	noRunner := runner.NewTestRunner()
	noRunner.ErrorToReturn = errors.New("no runner in this test")
	srv := grpc.NewServer()
	generated.RegisterNamespaceServiceServer(srv, service.NewNamespaceService(st, logger))
	generated.RegisterInstanceServiceServer(srv, service.NewInstanceService(st, manager.NewTestRunnerManager(noRunner), logger))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	c, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5 * time.Second, CallTimeout: callTimeout, Logger: logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c, st, srv
}

func next[E any](t *testing.T, events <-chan E) (E, bool) {
	t.Helper()
	select {
	case event, ok := <-events:
		return event, ok
	case <-time.After(5 * time.Second):
		require.Fail(t, "nothing came from the watch")
		panic("unreachable")
	}
}

func TestWatchInstances(t *testing.T) {
	c, st, srv := watchedServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inst := &types.Instance{ID: "web-0", Name: "web-0", Namespace: "default", Status: types.InstanceStatusPending,
		Metadata: &types.InstanceMetadata{}}
	require.NoError(t, st.Create(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
	requireNext := func(events <-chan client.InstanceWatchEvent, eventType string, status types.InstanceStatus) {
		t.Helper()
		event, _ := next(t, events)
		require.NoError(t, event.Error)
		require.Equal(t, eventType, event.EventType)
		require.Equal(t, status, event.Instance.Status)
	}

	events := client.NewInstanceClient(c).WatchInstances(ctx, "default", "", "", "")
	stopped, stop := context.WithCancel(ctx)
	other := client.NewInstanceClient(c).WatchInstances(stopped, "default", "", "", "")
	requireNext(events, "ADDED", types.InstanceStatusPending)
	requireNext(other, "ADDED", types.InstanceStatusPending)

	running := *inst
	running.Status = types.InstanceStatusRunning
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &running))
	requireNext(events, "MODIFIED", types.InstanceStatusRunning)
	require.NoError(t, st.Delete(ctx, types.ResourceTypeInstance, "default", inst.ID))
	requireNext(events, "DELETED", types.InstanceStatusRunning)

	stop() // while other has an event nobody takes
	requireCloses(t, other)

	srv.Stop()
	event, _ := next(t, events)
	require.ErrorContains(t, event.Error, "unavailable")
	_, open := next(t, events)
	require.False(t, open, "it must not go on polling a server that is gone")
}

func TestWatchNamespaces(t *testing.T) {
	c, st, srv := watchedServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	namespaces := repos.NewNamespaceRepo(st)
	require.NoError(t, namespaces.Create(ctx, &types.Namespace{Name: "first"}))
	requireNext := func(events <-chan client.NamespaceWatchEvent, eventType, name string) {
		t.Helper()
		event, _ := next(t, events)
		require.NoError(t, event.Error)
		require.Equal(t, eventType, event.EventType)
		require.Equal(t, name, event.Namespace.Name)
	}

	nc := client.NewNamespaceClient(c)
	events, err := nc.WatchNamespaces(ctx, nil, nil)
	require.NoError(t, err)
	stopped, stop := context.WithCancel(ctx)
	other, err := nc.WatchNamespaces(stopped, nil, map[string]string{"name": "first"})
	require.NoError(t, err)
	requireNext(events, "ADDED", "first")
	requireNext(other, "ADDED", "first")

	time.Sleep(2 * callTimeout)
	require.NoError(t, namespaces.Create(ctx, &types.Namespace{Name: "later"}))
	requireNext(events, "ADDED", "later")
	require.NoError(t, st.Delete(ctx, types.ResourceTypeNamespace, "system", "later"))
	requireNext(events, "DELETED", "later")

	stop()
	requireCloses(t, other)

	srv.Stop()
	event, _ := next(t, events)
	require.ErrorContains(t, event.Error, "unavailable")
	_, open := next(t, events)
	require.False(t, open)
}

func requireCloses[E any](t *testing.T, events <-chan E) {
	t.Helper()
	for {
		if _, open := next(t, events); !open {
			return
		}
	}
}

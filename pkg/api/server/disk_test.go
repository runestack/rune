package server

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestMethodDiskUse_Complete(t *testing.T) {
	declared := map[string]bool{}
	protoregistry.GlobalFiles.RangeFilesByPackage("rune.api", func(f protoreflect.FileDescriptor) bool {
		for i := 0; i < f.Services().Len(); i++ {
			svc := f.Services().Get(i)
			for j := 0; j < svc.Methods().Len(); j++ {
				m := svc.Methods().Get(j)
				if m.IsStreamingClient() || m.IsStreamingServer() {
					continue
				}
				key := diskMethodKey("/" + string(svc.FullName()) + "/" + string(m.Name()))
				declared[key] = true
				_, ok := methodDiskUse[key]
				require.True(t, ok, "add %s to methodDiskUse", key)
			}
		}
		return true
	})
	require.NotEmpty(t, declared)
	for key, use := range methodDiskUse {
		require.True(t, declared[key], "%s doesn't exist", key)
		if method := key[strings.Index(key, "/")+1:]; strings.HasPrefix(method, "Delete") || strings.HasPrefix(method, "Remove") {
			require.Equal(t, diskWrites, use, "%s must work while the disk is nearly full", key)
		}
	}
}

// A real server, so that leaving out the interceptor or the warning fails.
func TestServer_RefusesAndWarnsOnANearlyFullDisk(t *testing.T) {
	var free atomic.Uint64
	free.Store(300)
	st := store.NewTestStore()
	st.SetDiskGuard(store.NewTestDiskGuard(&free))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())
	s, err := New(WithStore(st), WithLogger(log.NewTestLogger()), WithGRPCAddr(addr),
		WithOrchestrator(orchestrator.NewFakeOrchestrator()))
	require.NoError(t, err)
	require.NoError(t, s.Start(wiring.Node{}))
	defer s.Stop()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	ctx := context.Background()

	namespaces := generated.NewNamespaceServiceClient(conn)
	_, err = namespaces.CreateNamespace(ctx, &generated.CreateNamespaceRequest{Namespace: &generated.Namespace{Name: "a"}})
	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	_, err = namespaces.ListNamespaces(ctx, &generated.ListNamespacesRequest{})
	require.NoError(t, err)

	health, err := generated.NewHealthServiceClient(conn).GetHealth(ctx, &generated.GetHealthRequest{ComponentType: "warnings"})
	require.NoError(t, err)
	require.Len(t, health.Warnings, 1)
	require.Equal(t, "disk-nearly-full", health.Warnings[0].Code)
}

func TestDiskUnaryInterceptor(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", &types.Service{Name: "web", Namespace: "default", Scale: 3}))
	var free atomic.Uint64
	st.SetDiskGuard(store.NewTestDiskGuard(&free))
	s := &APIServer{store: st}

	call := func(method string, req interface{}) bool {
		ran := false
		_, err := s.diskUnaryInterceptor()(ctx, req, &grpc.UnaryServerInfo{FullMethod: "/rune.api." + method},
			func(context.Context, interface{}) (interface{}, error) { ran = true; return nil, nil })
		require.Equal(t, ran, err == nil)
		if err != nil {
			require.Equal(t, codes.ResourceExhausted, status.Code(err))
		}
		return ran
	}
	scale := func(n int32) *generated.ScaleServiceRequest {
		return &generated.ScaleServiceRequest{Name: "web", Scale: n}
	}
	for _, tc := range []struct {
		method               string
		req                  interface{}
		plenty, nearly, full bool
	}{
		{"ReleaseService/Cast", nil, true, false, false},
		{"ReleaseService/CancelRelease", nil, true, true, true},
		{"SomeService/NotListed", nil, true, false, false},
		{"ServiceService/DeleteService", nil, true, true, false},
		{"ReleaseService/ListReleases", nil, true, true, true},
		{"AuthService/Refresh", nil, true, true, true}, // refused later, see session.Manager
		{"ServiceService/ScaleService", scale(4), true, false, false},
		{"ServiceService/ScaleService", scale(0), true, true, false},
	} {
		for mb, want := range map[uint64]bool{600: tc.plenty, 400: tc.nearly, 100: tc.full} {
			free.Store(mb)
			require.Equal(t, want, call(tc.method, tc.req), "%s %v at %d MB", tc.method, tc.req, mb)
		}
	}
}

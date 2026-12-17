package server

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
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
		{"SomeService/NotListed", nil, true, false, false},
		{"ServiceService/DeleteService", nil, true, true, false},
		{"ReleaseService/ListReleases", nil, true, true, true},
		{"ServiceService/ScaleService", scale(4), true, false, false},
		{"ServiceService/ScaleService", scale(0), true, true, false},
	} {
		for mb, want := range map[uint64]bool{600: tc.plenty, 400: tc.nearly, 100: tc.full} {
			free.Store(mb)
			require.Equal(t, want, call(tc.method, tc.req), "%s %v at %d MB", tc.method, tc.req, mb)
		}
	}
}

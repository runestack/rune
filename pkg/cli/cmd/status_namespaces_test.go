package cmd

import (
	"context"
	"net"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type namespacesRefused struct {
	generated.UnimplementedNamespaceServiceServer
	code codes.Code
}

func (s namespacesRefused) ListNamespaces(context.Context, *generated.ListNamespacesRequest) (*generated.ListNamespacesResponse, error) {
	return nil, status.Error(s.code, "the server's reason")
}

func TestStatus_NamesTheOptionForOneNamespace(t *testing.T) {
	for code, want := range map[codes.Code]string{
		codes.PermissionDenied: "failed to list namespaces: permission denied: the server's reason\nTo see one namespace, use `rune status -n <namespace>`",
		codes.Unavailable:      "failed to list namespaces: service unavailable: the server's reason",
	} {
		t.Run(code.String(), func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			srv := grpc.NewServer()
			generated.RegisterNamespaceServiceServer(srv, namespacesRefused{code: code})
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)
			api, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5e9, CallTimeout: 5e9})
			require.NoError(t, err)
			t.Cleanup(func() { _ = api.Close() })

			_, err = collectStatus(api, &statusOptions{global: true})
			require.EqualError(t, err, want)
		})
	}
}

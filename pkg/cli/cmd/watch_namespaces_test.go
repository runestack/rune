package cmd

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// namespaceEvents sends one namespace, and ends the watch as end does.
type namespaceEvents struct {
	generated.UnimplementedNamespaceServiceServer
	end func(ctx context.Context) error
}

func (n namespaceEvents) WatchNamespaces(_ *generated.WatchNamespacesRequest, stream grpc.ServerStreamingServer[generated.WatchNamespacesResponse]) error {
	if err := stream.Send(&generated.WatchNamespacesResponse{Namespace: &generated.Namespace{Name: "team-a"},
		EventType: generated.EventType_EVENT_TYPE_ADDED}); err != nil {
		return err
	}
	return n.end(stream.Context())
}

func TestWatchNamespaces_Ends(t *testing.T) {
	for name, tc := range map[string]struct {
		end     func(context.Context) error
		timeout string
		wantErr string
	}{
		"timeout":        {end: func(ctx context.Context) error { <-ctx.Done(); return nil }, timeout: "500ms"},
		"wrong timeout":  {timeout: "soon", wantErr: "invalid timeout value"},
		"server stops":   {end: func(context.Context) error { return nil }, wantErr: "the server ended the watch"},
		"server refuses": {end: func(context.Context) error { return status.Error(codes.PermissionDenied, "not you") }, wantErr: "watch error: permission denied: not you"},
	} {
		t.Run(name, func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			srv := grpc.NewServer()
			generated.RegisterNamespaceServiceServer(srv, namespaceEvents{end: tc.end})
			go func() { _ = srv.Serve(lis) }()
			defer srv.Stop()
			c, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second, Logger: log.NewTestLogger()})
			require.NoError(t, err)
			defer c.Close()

			err = watchNamespaces(context.Background(), client.NewNamespaceClient(c), "", &getOptions{watchTimeout: tc.timeout})
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

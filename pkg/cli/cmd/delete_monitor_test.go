package cmd

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// The service disappears after GetService and before the server takes its
// initial watch snapshot. There is neither an ADDED nor a DELETED event.
type missedDeletion struct {
	unfollowable
	watching  atomic.Bool
	confirmed atomic.Bool
}

func (s *missedDeletion) WatchServices(_ *generated.WatchServicesRequest, stream grpc.ServerStreamingServer[generated.WatchServicesResponse]) error {
	s.watching.Store(true)
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (s *missedDeletion) GetDeletionStatus(context.Context, *generated.GetDeletionStatusRequest) (*generated.GetDeletionStatusResponse, error) {
	op := &generated.DeletionOperation{ServiceName: "web", Status: "pending"}
	if s.watching.Load() {
		op.Status = "completed"
		s.confirmed.Store(true)
	}
	return &generated.GetDeletionStatusResponse{Operation: op}, nil
}

func TestDeleteServiceMissedWatchEvent(t *testing.T) {
	t.Setenv("RUNE_CLI_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	service := &missedDeletion{}
	generated.RegisterServiceServiceServer(srv, service)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	opts := &deleteOptions{force: true, output: "text"}
	opts.namespace, opts.addressOverride = "default", lis.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, runServiceDelete(ctx, "web", opts))
	require.True(t, service.confirmed.Load(), "the operation should confirm completion")
}

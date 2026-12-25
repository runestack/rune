package cmd

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errRefused = status.Error(codes.PermissionDenied, `"ci" is not permitted to services`)

// unfollowable takes changes, but refuses to say how they go. The refusal of
// deletionStatus or else of the watch is what a deletion meets.
type unfollowable struct {
	generated.UnimplementedServiceServiceServer
	deletionStatus error
}

func (unfollowable) GetService(context.Context, *generated.GetServiceRequest) (*generated.ServiceResponse, error) {
	return &generated.ServiceResponse{Service: &generated.Service{Name: "web", Namespace: "default", Scale: 1}}, nil
}

func (unfollowable) ScaleService(context.Context, *generated.ScaleServiceRequest) (*generated.ServiceResponse, error) {
	return &generated.ServiceResponse{Status: &generated.Status{}}, nil
}

func (unfollowable) DeleteService(context.Context, *generated.DeleteServiceRequest) (*generated.DeleteServiceResponse, error) {
	return &generated.DeleteServiceResponse{DeletionId: "d", Status: &generated.Status{}}, nil
}

func (u unfollowable) GetDeletionStatus(context.Context, *generated.GetDeletionStatusRequest) (*generated.GetDeletionStatusResponse, error) {
	return &generated.GetDeletionStatusResponse{Operation: &generated.DeletionOperation{ServiceName: "web"}}, u.deletionStatus
}

func (unfollowable) WatchScaling(*generated.WatchScalingRequest, grpc.ServerStreamingServer[generated.ScalingStatusResponse]) error {
	return errRefused
}

func (unfollowable) WatchServices(*generated.WatchServicesRequest, grpc.ServerStreamingServer[generated.WatchServicesResponse]) error {
	return errRefused
}

func TestAcceptedChangesThatMayNotBeFollowed(t *testing.T) {
	t.Setenv("RUNE_CLI_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	serve := func(u unfollowable) string {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := grpc.NewServer()
		generated.RegisterServiceServiceServer(srv, u)
		go func() { _ = srv.Serve(lis) }()
		t.Cleanup(srv.Stop)
		return lis.Addr().String()
	}
	requireSaid := func(err error, change string) {
		t.Helper()
		require.ErrorContains(t, err, "the server accepted the "+change)
		require.ErrorContains(t, err, `"ci" is not permitted to services`)
		require.NotContains(t, err.Error(), "rpc error")
		require.Equal(t, 1, exitCode(err))
	}

	scaleClientAddr, stopClientAddr = serve(unfollowable{}), serve(unfollowable{})
	t.Cleanup(func() { scaleClientAddr, stopClientAddr = "", "" })
	requireSaid(runScale(nil, []string{"web", "2"}), "scaling")
	requireSaid(runStop(nil, []string{"web"}), "scaling")

	for _, refusal := range []error{nil, errRefused} {
		opts := &deleteOptions{force: true, output: "text"}
		opts.namespace, opts.addressOverride = "default", serve(unfollowable{deletionStatus: refusal})
		requireSaid(runServiceDelete(context.Background(), "web", opts), "deletion")
	}
}

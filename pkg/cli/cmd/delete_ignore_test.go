package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --ignore-not-found passes only the server's NotFound. A server failure
// whose text says "not found", as a corrupt Badger read's does, must fail.
func TestDeleteOptions_IgnoresOnlyNotFound(t *testing.T) {
	missing := fmt.Errorf("service %w: default/web", client.ErrNotFound)
	failed := errors.New("failed to delete service: read service default/web for deletion: file with ID: 3 not found (code 13)")

	opts := &deleteOptions{ignoreNotFound: true}
	assert.True(t, opts.ignores(missing))
	assert.False(t, opts.ignores(failed))
	assert.False(t, (&deleteOptions{}).ignores(missing), "without the flag")
}

// serviceLookup answers every service lookup with err.
type serviceLookup struct {
	generated.UnimplementedServiceServiceServer
	err error
}

func (s serviceLookup) GetService(context.Context, *generated.GetServiceRequest) (*generated.ServiceResponse, error) {
	return nil, s.err
}

// Without --force, the service is looked up to show what would be deleted.
func TestRunServiceDelete_IgnoresNotFoundBeforeConfirming(t *testing.T) {
	t.Setenv("RUNE_CLI_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	del := func(lookup error, ignore bool) error {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := grpc.NewServer()
		generated.RegisterServiceServiceServer(srv, serviceLookup{err: lookup})
		go func() { _ = srv.Serve(lis) }()
		defer srv.Stop()
		opts := &deleteOptions{ignoreNotFound: ignore, output: "text"}
		opts.namespace, opts.addressOverride = "default", lis.Addr().String()
		return runServiceDelete(context.Background(), "ghost", opts)
	}

	missing := status.Error(codes.NotFound, "service not found")
	require.NoError(t, del(missing, true))
	require.ErrorIs(t, del(missing, false), client.ErrNotFound)
	require.Error(t, del(status.Error(codes.Internal, "file with ID: 3 not found"), true))
}

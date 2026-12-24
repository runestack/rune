package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type listedServices struct {
	generated.UnimplementedServiceServiceServer
	services []*types.Service
}

func (s listedServices) ListServices(context.Context, *generated.ListServicesRequest) (*generated.ListServicesResponse, error) {
	resp := &generated.ListServicesResponse{}
	for _, svc := range s.services {
		resp.Services = append(resp.Services, client.ServiceToProto(svc))
	}
	return resp, nil
}

func TestStatus_CountsServicesBeingDeletedAndStopped(t *testing.T) {
	t.Setenv("RUNE_CLI_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterServiceServiceServer(srv, listedServices{services: []*types.Service{
		{Name: "api", Namespace: "default", Status: types.ServiceStatusDeleted},
		{Name: "db", Namespace: "default", Status: types.ServiceStatusPending},
		{Name: "web", Namespace: "default", Status: types.ServiceStatusStopping},
	}})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	opts := &statusOptions{}
	opts.namespace, opts.addressOverride = "default", lis.Addr().String()
	api, err := createAPIClient(&opts.cmdOptions)
	require.NoError(t, err)
	defer api.Close()
	report, err := collectStatus(api, opts)
	require.NoError(t, err)
	require.Len(t, report.Namespaces, 1)
	got := report.Namespaces[0].Summary
	assert.Equal(t, statusSummary{Total: 3, Deleting: 1, Pending: 1, Stopping: 1}, got)

	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	require.NoError(t, err)
	defer out.Close()
	renderHeader(out, report.Namespaces[0], false)
	text, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	for _, want := range []string{`Deleting +1\n`, `Pending +1\n`, `Stopping +1\n`} {
		assert.Regexp(t, want, string(text))
	}
}

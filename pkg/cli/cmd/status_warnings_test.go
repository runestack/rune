package cmd

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type warningServer struct {
	generated.UnimplementedHealthServiceServer
	warnings []*generated.HealthWarning
	err      error
}

func (s *warningServer) GetHealth(_ context.Context, req *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	if req.ComponentType == "warnings" && s.err == nil {
		return &generated.GetHealthResponse{Warnings: s.warnings}, nil
	}
	return nil, s.err
}

func (s *warningServer) GetServerVersion(context.Context, *generated.GetServerVersionRequest) (*generated.GetServerVersionResponse, error) {
	return &generated.GetServerVersionResponse{Version: "v1"}, nil
}

func collectFrom(t *testing.T, server *warningServer) *clusterReport {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterHealthServiceServer(srv, server)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	api, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5e9, CallTimeout: 5e9})
	require.NoError(t, err)
	t.Cleanup(func() { _ = api.Close() })
	return collectCluster(api)
}

func TestStatus_ShowsWarnings(t *testing.T) {
	c := collectFrom(t, &warningServer{warnings: []*generated.HealthWarning{
		{Code: "a", Status: generated.HealthStatus_HEALTH_STATUS_UNHEALTHY, Message: "it is broken", Action: "fix it"},
		{Code: "b", Status: generated.HealthStatus_HEALTH_STATUS_DEGRADED, Message: "it soon will be"},
	}})
	require.Equal(t, &[]warningBrief{
		{Code: "a", Severity: "error", Message: "it is broken", Action: "fix it"},
		{Code: "b", Severity: "warning", Message: "it soon will be"},
	}, c.Warnings)

	out := captureCluster(t, c)
	require.Contains(t, out, "  Warning:    it is broken\n              fix it\n  Warning:    it soon will be\n")
}

// A script must be able to tell "no warnings" from "no answer".
func TestStatus_NoWarningsIsNotNoAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		json string
		text string
	}{
		"none":           {nil, `{"serverVersion":"v1","warnings":[]}`, ""},
		"older server":   {status.Error(codes.InvalidArgument, "unknown component type"), `{"serverVersion":"v1"}`, ""},
		"not authorized": {status.Error(codes.PermissionDenied, "denied"), `{"serverVersion":"v1","warningsError":"denied"}`, "Warnings:   could not be read: denied"},
	} {
		t.Run(name, func(t *testing.T) {
			c := collectFrom(t, &warningServer{err: tc.err})
			got, err := json.Marshal(c)
			require.NoError(t, err)
			require.JSONEq(t, tc.json, string(got))
			out := captureCluster(t, c)
			require.Contains(t, out, tc.text)
			require.Equal(t, tc.text != "", strings.Contains(out, "Warning"))
		})
	}
}

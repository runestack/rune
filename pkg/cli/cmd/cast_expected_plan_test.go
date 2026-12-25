package cmd

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// planServer shows plan for every release and keeps what it is asked to cast.
type planServer struct {
	generated.UnimplementedReleaseServiceServer
	plan   *generated.Plan
	cast   *generated.ReleaseSpec
	during func() error // runs while it casts
	// history is the release's, newest first.
	history []*generated.Release
}

func (s *planServer) Plan(context.Context, *generated.PlanRequest) (*generated.PlanResponse, error) {
	return &generated.PlanResponse{Plan: s.plan}, nil
}

func (s *planServer) Cast(_ context.Context, req *generated.CastRequest) (*generated.CastResponse, error) {
	s.cast = req.Spec
	if s.during != nil {
		if err := s.during(); err != nil {
			return nil, err
		}
	}
	return &generated.CastResponse{Release: &generated.Release{Name: "app", Revision: 4}, Plan: s.plan}, nil
}

func (s *planServer) History(context.Context, *generated.HistoryRequest) (*generated.HistoryResponse, error) {
	return &generated.HistoryResponse{Revisions: s.history}, nil
}

func (s *planServer) GetRelease(context.Context, *generated.GetReleaseRequest) (*generated.ReleaseResponse, error) {
	if len(s.history) > 0 {
		return &generated.ReleaseResponse{Release: s.history[0]}, nil
	}
	return &generated.ReleaseResponse{Release: &generated.Release{Name: "app", Revision: 3}}, nil
}

func startPlanServer(t *testing.T, more ...func(*grpc.Server)) (*planServer, string) {
	t.Helper()
	s := &planServer{plan: &generated.Plan{Release: "app", Namespace: "default", Applyable: true, Revision: 3,
		CreatedAt: "2026-12-17T04:00:00Z", Changes: []*generated.PlannedChange{{
			Ref: &generated.OwnerRef{ResourceType: "configmap", Namespace: "default", Name: "cfg"}, Action: generated.Action_ACTION_UPDATE,
		}}}}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterReleaseServiceServer(srv, s)
	for _, register := range more {
		register(srv)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return s, lis.Addr().String()
}

func shownPlan(s *planServer) *generated.Plan {
	shown := proto.Clone(s.plan).(*generated.Plan)
	shown.Applyable = false // only the server decides that
	return shown
}

func TestCast_SendsThePlanItShowed(t *testing.T) {
	s, addr := startPlanServer(t)
	writeCLIConfig(t, "contexts: {}\n")
	old := viper.GetString("contexts.default.server")
	viper.Set("contexts.default.server", addr)
	t.Cleanup(func() { viper.Set("contexts.default.server", old) })
	file := filepath.Join(t.TempDir(), "app.yaml")
	writeFile(t, file, "configmap: {name: cfg, data: {k: v}}\n")

	for _, yes := range []bool{false, true} {
		require.NoError(t, runCast(context.Background(), []string{file}, optsNS("default", &castOptions{timeoutStr: "10s", yes: yes})))
		if yes {
			require.Nil(t, s.cast.ExpectedPlan, "--yes accepts any plan")
			continue
		}
		require.True(t, proto.Equal(shownPlan(s), s.cast.ExpectedPlan), "sent %v", s.cast.ExpectedPlan)
	}
}

func TestPlanRollback_ExpectsThePlanItShowed(t *testing.T) {
	_, addr := startPlanServer(t)
	api, err := client.NewClient(&client.ClientOptions{Address: addr, DialTimeout: 5e9, CallTimeout: 5e9})
	require.NoError(t, err)
	t.Cleanup(func() { _ = api.Close() })
	target := releaseRevision{number: 2, final: &types.Release{}}
	rendered := &renderedRelease{namespace: "default", payloads: newCastPayloads()}

	spec, _, err := planRollback(api, &types.Release{Name: "app", Revision: 3}, target, rendered,
		optsNS("default", &castOptions{releaseName: "app", yes: true}), false)
	require.NoError(t, err)
	require.NotNil(t, spec.Expected, "also with --yes")
	require.Equal(t, 3, spec.Expected.Revision)
	require.Len(t, spec.Expected.Changes, 1)
}

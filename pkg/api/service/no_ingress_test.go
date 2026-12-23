package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestServices_SayThatNothingServesTheirAddress(t *testing.T) {
	exposed := &types.Service{Name: "web", Namespace: "prod", Expose: &types.ServiceExpose{Host: "web.example.com", Port: "80"}}
	internal := &types.Service{Name: "db", Namespace: "prod"}

	for _, tc := range []struct {
		name      string
		noIngress bool
		service   *types.Service
		want      bool
	}{
		{"exposed, no edge node", true, exposed, true},
		{"exposed, edge node", false, exposed, false},
		{"not exposed, no edge node", true, internal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &ServiceService{}
			s.SetNoIngress(tc.noIngress)
			got, err := client.ProtoToService(s.toProto(tc.service))
			require.NoError(t, err)
			require.Equal(t, tc.want, got.ExposeUnserved)
		})
	}
}

func TestPlan_SaysThatThereIsNoIngress(t *testing.T) {
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	for _, want := range []bool{false, true} {
		s.SetNoIngress(want)
		resp, err := s.Plan(context.Background(), &generated.PlanRequest{Spec: webCastRequest(t, false).Spec})
		require.NoError(t, err)
		require.Equal(t, want, resp.NoIngress)
	}
}

package server

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestWithWarnings_ReachesTheHealthService(t *testing.T) {
	st := store.NewTestStore()
	require.NoError(t, st.Open(""))
	s, err := New(WithStore(st), WithLogger(log.NewTestLogger()), WithOrchestrator(orchestrator.NewFakeOrchestrator()),
		WithWarnings(func() []types.Warning { return []types.Warning{{Code: "x", Message: "something"}} }))
	require.NoError(t, err)
	require.NoError(t, s.Prepare())

	resp, err := s.healthService.GetHealth(context.Background(), &generated.GetHealthRequest{ComponentType: "warnings"})
	require.NoError(t, err)
	require.Len(t, resp.Warnings, 1)
	require.Equal(t, "x", resp.Warnings[0].Code)
}

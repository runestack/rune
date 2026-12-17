package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestWarnings(t *testing.T) {
	svc := NewHealthService(store.NewTestStore(), nil, log.NewTestLogger())
	ask := func() []*generated.HealthWarning {
		resp, err := svc.GetHealth(context.Background(), &generated.GetHealthRequest{ComponentType: "warnings"})
		require.NoError(t, err)
		require.Empty(t, resp.Components)
		return resp.Warnings
	}
	require.Empty(t, ask())

	var several []types.Warning
	svc.AddWarnings(func() []types.Warning { return several })
	svc.AddWarnings(func() []types.Warning { return []types.Warning{{Code: "c", Message: "third"}} })
	require.Len(t, ask(), 1, "a source with nothing to report adds nothing")

	several = []types.Warning{{Code: "a", Message: "first", Action: "do this"}, {Code: "b", Message: "second", Error: true}}
	got := ask()
	require.Len(t, got, 3)
	require.Equal(t, "a", got[0].Code)
	require.Equal(t, "first", got[0].Message)
	require.Equal(t, "do this", got[0].Action)
	require.Equal(t, generated.HealthStatus_HEALTH_STATUS_DEGRADED, got[0].Status)
	require.Equal(t, generated.HealthStatus_HEALTH_STATUS_UNHEALTHY, got[1].Status)
	require.Equal(t, "c", got[2].Code)

	svc.AddWarnings(func() []types.Warning { panic("bug") })
	svc.AddWarnings(func() []types.Warning { return []types.Warning{{Code: "d", Message: "last"}} })
	got = ask()
	require.Len(t, got, 5)
	require.Equal(t, "warnings-incomplete", got[3].Code)
	require.Equal(t, "d", got[4].Code)
}

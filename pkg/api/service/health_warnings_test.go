package service

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/stretchr/testify/require"
)

func TestWarnings(t *testing.T) {
	var free atomic.Uint64
	st := store.NewTestStore()
	st.SetDiskGuard(store.NewTestDiskGuard(&free))
	svc := NewHealthService(st, nil, log.NewTestLogger())
	warnings := func(freeMB uint64) []*generated.ComponentHealth {
		free.Store(freeMB)
		resp, err := svc.GetHealth(context.Background(), &generated.GetHealthRequest{ComponentType: "warnings"})
		require.NoError(t, err)
		return resp.Components
	}

	require.Empty(t, warnings(5000))

	got := warnings(300)
	require.Len(t, got, 1)
	require.Equal(t, "disk", got[0].Name)
	require.Equal(t, generated.HealthStatus_HEALTH_STATUS_DEGRADED, got[0].Status)
	require.Contains(t, got[0].Message, "300 MB free")

	svc.AddWarning("other", func() (generated.HealthStatus, string, bool) {
		return generated.HealthStatus_HEALTH_STATUS_DEGRADED, "something else", false
	})
	got = warnings(100)
	require.Len(t, got, 2)
	require.Equal(t, generated.HealthStatus_HEALTH_STATUS_UNHEALTHY, got[0].Status)
	require.Equal(t, "something else", got[1].Message)
}

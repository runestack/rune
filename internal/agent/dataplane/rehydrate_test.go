package dataplane

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/networking/endpoints"
	"github.com/runestack/rune/pkg/types"
)

// The dataplane reads everything again when events it hasn't seen were pruned
// from the log. A service deleted in those events must not keep its endpoints.
func TestHydrate_ForgetsDeletedEndpoints(t *testing.T) {
	ctx := context.Background()
	olog := newTestOlog(t)
	dp, err := New(Config{OrderedLog: olog, Mode: ModeDev, Node: StaticNodeID("nodeA")})
	require.NoError(t, err)
	pub := endpoints.NewPublisher(olog)
	for _, id := range []string{"gone", "kept", "empty"} {
		require.NoError(t, pub.Update(ctx, id, []types.Endpoint{{IP: "10.0.0.1", Port: 80, Healthy: true}}))
	}
	_, err = dp.hydrate(ctx)
	require.NoError(t, err)
	_, ok := dp.cache.Get("gone")
	require.True(t, ok)
	for _, id := range []string{"gone", "kept", "empty"} {
		defer dp.proxy.withdrawals.track(id, nil, nil, types.Endpoint{IP: "10.0.0.1"})()
	}

	require.NoError(t, pub.Delete(ctx, "gone"))
	require.NoError(t, pub.Update(ctx, "empty", nil))
	_, err = dp.hydrate(ctx)
	require.NoError(t, err)

	_, ok = dp.cache.Get("gone")
	assert.False(t, ok, "a deleted service kept its endpoints")
	kept, _ := dp.cache.Healthy("kept")
	assert.Len(t, kept, 1)
	eps, ok := dp.cache.Get("empty")
	assert.True(t, ok, "a service with no endpoints is still known")
	assert.Empty(t, eps)

	limited := map[string]bool{}
	for id, conns := range dp.proxy.withdrawals.conns {
		for c := range conns {
			limited[id] = c.check != nil
		}
	}
	assert.Equal(t, map[string]bool{"gone": true, "kept": false, "empty": true}, limited)
}

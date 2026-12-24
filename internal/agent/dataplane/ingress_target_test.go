package dataplane

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

func ingressDataplane(t *testing.T, pol *types.ServiceNetworkPolicy) (*Subsystem, *types.Service) {
	t.Helper()
	dp, err := New(Config{OrderedLog: newTestOlog(t), Mode: ModeDev, Node: StaticNodeID("nodeA")})
	require.NoError(t, err)
	dp.markFresh()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		dp.proxy.Shutdown(ctx)
	})
	svc := vipService(mustFreePort(t), 8080, "")
	svc.NetworkPolicy = pol
	require.NoError(t, dp.RegisterService(svc))
	dp.cache.Set("id-a", []types.Endpoint{
		{IP: "127.0.0.2", Healthy: true}, {IP: "127.0.0.3", Healthy: true}, {IP: "127.0.0.4", Healthy: true},
	})
	return dp, svc
}

// Requests that come one after another used to share a pooled connection to
// the service address, and so one instance.
func TestIngressTarget_SpreadsRequestsOneAfterAnother(t *testing.T) {
	dp, svc := ingressDataplane(t, nil)
	got := map[string]int{}
	for range 300 {
		target, ok := dp.IngressTarget("id-a", svc.Ports[0].Port, true)
		require.True(t, ok)
		got[target]++
	}
	assert.Len(t, got, 3, "requests per instance: %v", got)
	for target, n := range got {
		assert.Greater(t, n, 50, target)
	}
}

// The policy sees the request as coming from the service's own address, as it
// did when the ingress dialled that address.
func TestIngressTarget_PolicyAsBefore(t *testing.T) {
	from := func(peer types.NetworkPolicyPeer) *types.ServiceNetworkPolicy {
		return &types.ServiceNetworkPolicy{Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{peer}}}}
	}
	for name, tc := range map[string]struct {
		pol  *types.ServiceNetworkPolicy
		want bool
	}{
		"no policy":                   {nil, true},
		"another service":             {from(types.NetworkPolicyPeer{Service: "client"}), false},
		"a range without the address": {from(types.NetworkPolicyPeer{CIDR: "203.0.113.0/24"}), false},
		"a range with the address":    {from(types.NetworkPolicyPeer{CIDR: "127.0.0.0/8"}), true},
	} {
		t.Run(name, func(t *testing.T) {
			dp, svc := ingressDataplane(t, tc.pol)
			_, ok := dp.IngressTarget("id-a", svc.Ports[0].Port, true)
			assert.Equal(t, tc.want, ok, "with the policy")
			_, ok = dp.IngressTarget("id-a", svc.Ports[0].Port, false)
			assert.True(t, ok, "without it")
		})
	}
}

func TestIngressTarget_Refuses(t *testing.T) {
	dp, svc := ingressDataplane(t, nil)
	port := svc.Ports[0].Port

	_, ok := dp.IngressTarget("id-a", port+1, true)
	assert.False(t, ok, "a port without a listener")
	_, ok = dp.IngressTarget("id-b", port, false)
	assert.False(t, ok, "another service")

	dp.lastEventMu.Lock()
	dp.lastEvent = time.Now().Add(-time.Hour)
	dp.lastEventMu.Unlock()
	_, ok = dp.IngressTarget("id-a", port, true)
	assert.False(t, ok, "a stale watch, with the policy")
	_, ok = dp.IngressTarget("id-a", port, false)
	assert.True(t, ok, "a stale watch, without it: the ingress's own ports never checked")

	dp.cache.Set("id-a", nil)
	_, ok = dp.IngressTarget("id-a", port, false)
	assert.False(t, ok, "no instances")

	dp.UnregisterService("id-a")
	_, ok = dp.IngressTarget("id-a", port, false)
	assert.False(t, ok, "a deleted service")
}

package ingressctl

import (
	"context"
	"testing"

	"github.com/runestack/rune/internal/agent/dataplane"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedService(t *testing.T, st *store.TestStore, svc types.Service) {
	t.Helper()
	require.NoError(t, st.CreateService(context.Background(), &svc))
}

func TestResolve_PrefersVIP(t *testing.T) {
	st := store.NewTestStore()
	seedService(t, st, types.Service{
		ID:        "svc-1",
		Namespace: "prod",
		Name:      "docs",
		Discovery: &types.ServiceDiscovery{VIP: "10.96.0.14"},
	})
	c := New(Config{Store: st, Cache: dataplane.NewCache()})
	target, ok := c.Resolve("prod", "docs", 3000)
	require.True(t, ok)
	assert.Equal(t, "10.96.0.14:3000", target)
}

func TestResolve_FallsBackToCacheByServiceID(t *testing.T) {
	st := store.NewTestStore()
	seedService(t, st, types.Service{
		ID:        "svc-1",
		Namespace: "prod",
		Name:      "docs",
	})
	cache := dataplane.NewCache()
	cache.Set("svc-1", []types.Endpoint{{IP: "172.17.0.3", Port: 3000, Healthy: true}})
	c := New(Config{Store: st, Cache: cache})
	target, ok := c.Resolve("prod", "docs", 3000)
	require.True(t, ok)
	assert.Equal(t, "172.17.0.3:3000", target)
}

func TestResolve_ReservedPort80UsesCacheNotVIP(t *testing.T) {
	st := store.NewTestStore()
	seedService(t, st, types.Service{
		ID:        "svc-landing",
		Namespace: "prod",
		Name:      "landing",
		Discovery: &types.ServiceDiscovery{VIP: "10.96.0.13"},
	})
	cache := dataplane.NewCache()
	cache.Set("svc-landing", []types.Endpoint{{IP: "172.17.0.2", Port: 80, Healthy: true}})
	c := New(Config{
		Store:             st,
		Cache:             cache,
		ReservedHostPorts: []int{80, 443},
	})
	target, ok := c.Resolve("prod", "landing", 80)
	require.True(t, ok)
	assert.Equal(t, "172.17.0.2:80", target)
}

func TestResolve_SpreadsOverHealthyInstances(t *testing.T) {
	instance := func(ip, node string, healthy bool) types.Endpoint {
		return types.Endpoint{IP: ip, Port: 80, Healthy: healthy, Metadata: map[string]string{"node_id": node}}
	}
	cache := dataplane.NewCache()
	cache.Set("svc-landing", []types.Endpoint{
		instance("172.17.0.2", "other", true), instance("172.17.0.3", "here", true),
		instance("172.17.0.4", "here", false), instance("172.17.0.5", "here", true),
	})
	for pref, want := range map[string][]string{
		dataplane.LocalityNone:        {"172.17.0.2:80", "172.17.0.3:80", "172.17.0.5:80"},
		dataplane.LocalityPreferLocal: {"172.17.0.3:80", "172.17.0.5:80"},
		dataplane.LocalityLocalOnly:   {"172.17.0.3:80", "172.17.0.5:80"},
	} {
		st := store.NewTestStore()
		seedService(t, st, types.Service{
			ID: "svc-landing", Namespace: "prod", Name: "landing",
			Discovery: &types.ServiceDiscovery{VIP: "10.96.0.13", LocalityPreference: pref},
		})
		c := New(Config{Store: st, Cache: cache, NodeID: "here", ReservedHostPorts: []int{80, 443}})
		got := map[string]int{}
		for range 3000 {
			target, ok := c.Resolve("prod", "landing", 80)
			require.True(t, ok)
			got[target]++
		}
		assert.Len(t, got, len(want), pref)
		for _, target := range want {
			assert.Greater(t, got[target], 500, "%s, locality %q", target, pref)
		}
	}
}

func TestResolve_RejectsZeroPort(t *testing.T) {
	st := store.NewTestStore()
	seedService(t, st, types.Service{
		ID:        "svc-1",
		Namespace: "prod",
		Name:      "docs",
		Discovery: &types.ServiceDiscovery{VIP: "10.96.0.14"},
	})
	c := New(Config{Store: st, Cache: dataplane.NewCache()})
	_, ok := c.Resolve("prod", "docs", 0)
	assert.False(t, ok, "port 0 must not resolve")
}

func TestResolve_ServiceNotFound(t *testing.T) {
	st := store.NewTestStore()
	c := New(Config{Store: st, Cache: dataplane.NewCache()})
	_, ok := c.Resolve("prod", "missing", 3000)
	assert.False(t, ok, "unknown service must not resolve")
}

func TestResolve_IgnoresStaleNameKeyedCache(t *testing.T) {
	st := store.NewTestStore()
	seedService(t, st, types.Service{
		ID:        "svc-1",
		Namespace: "prod",
		Name:      "docs",
		Discovery: &types.ServiceDiscovery{VIP: "10.96.0.14"},
	})
	cache := dataplane.NewCache()
	cache.Set("docs", []types.Endpoint{{IP: "172.17.0.7", Port: 3000, Healthy: true}})
	c := New(Config{Store: st, Cache: cache})
	target, ok := c.Resolve("prod", "docs", 3000)
	require.True(t, ok)
	assert.Equal(t, "10.96.0.14:3000", target)
}

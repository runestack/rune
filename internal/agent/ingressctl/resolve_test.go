package ingressctl

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/internal/agent/dataplane"
	"github.com/runestack/rune/pkg/networking/ingress"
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

type fakeTargets struct {
	target string
	ok     bool
	asked  []bool // checkPolicy of each call
}

func (f *fakeTargets) IngressTarget(serviceID string, port int, checkPolicy bool) (string, bool) {
	f.asked = append(f.asked, checkPolicy)
	return f.target, f.ok
}

func (f *fakeTargets) IngressTargetOther(failed string) (string, bool) {
	return "other-than-" + failed, f.ok
}

func (f *fakeTargets) DialIngress(context.Context, string) (net.Conn, error) {
	return nil, errors.New("not dialled here")
}

// A failed dial tells the ingress that it may try another instance, unless
// the request had already ended.
func TestDialUpstream_MarksUnreachable(t *testing.T) {
	c := &Controller{cfg: Config{Targets: &fakeTargets{ok: true}}}
	_, err := c.DialUpstream(context.Background(), "tcp", "x.rune-ingress:80")
	assert.ErrorIs(t, err, ingress.ErrUpstreamUnreachable)

	expired, stop := context.WithDeadline(context.Background(), time.Now())
	defer stop()
	_, err = c.DialUpstream(expired, "tcp", "x.rune-ingress:80")
	assert.ErrorIs(t, err, ingress.ErrUpstreamUnreachable, "a dial that ran out of time failed")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.DialUpstream(ctx, "tcp", "x.rune-ingress:80")
	assert.NotErrorIs(t, err, ingress.ErrUpstreamUnreachable)

	other, ok := c.ResolveOther("x.rune-ingress:80")
	assert.True(t, ok)
	assert.Equal(t, "other-than-x.rune-ingress:80", other)
}

// The dataplane chooses for each request, and applies the policy except on the
// ingress's own ports.
func TestResolve_AsksTheDataplane(t *testing.T) {
	st := store.NewTestStore()
	seedService(t, st, types.Service{
		ID: "svc-1", Namespace: "prod", Name: "docs",
		Ports:     []types.ServicePort{{Name: "http", Port: 3000}, {Name: "web", Port: 8080, TargetPort: 80}},
		Discovery: &types.ServiceDiscovery{VIP: "10.96.0.14"},
	})
	cache := dataplane.NewCache()
	cache.Set("svc-1", []types.Endpoint{{IP: "172.17.0.3", Healthy: true}})
	for _, tc := range []struct {
		name        string
		port        int
		ok          bool
		checkPolicy bool
		want        string
	}{
		{"its choice", 3000, true, true, "172.17.0.9:3000"},
		{"its refusal", 3000, false, true, ""},
		{"a targetPort the ingress owns", 8080, true, false, "172.17.0.9:3000"},
		{"no listener on a port the ingress owns", 8080, false, false, "172.17.0.3:80"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets := &fakeTargets{target: "172.17.0.9:3000", ok: tc.ok}
			if !tc.ok {
				targets.target = ""
			}
			c := New(Config{Store: st, Cache: cache, Targets: targets, ReservedHostPorts: []int{80, 443}})
			target, ok := c.Resolve("prod", "docs", tc.port)
			assert.Equal(t, tc.want, target)
			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, []bool{tc.checkPolicy}, targets.asked)
		})
	}
}

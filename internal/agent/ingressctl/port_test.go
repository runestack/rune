package ingressctl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/internal/agent/dataplane"
	"github.com/runestack/rune/pkg/networking/ingress"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// The VIP listens on the service's port, and the container on targetPort. If
// the ingress owns either one, the container is dialled.
func TestExposedPortReachesTheService(t *testing.T) {
	const vip, container = "10.96.0.14", "172.17.0.3"
	admin := types.ServicePort{Name: "admin", Port: 8181, TargetPort: 9181}
	for _, tc := range []struct {
		name   string
		expose string
		ports  []types.ServicePort
		own    []types.ServicePort // the instance's, if not the same
		noVIP  bool
		want   string
	}{
		{name: "port and targetPort differ", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 8080, TargetPort: 3000}}, want: vip + ":8080"},
		{name: "port and targetPort match", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 3000, TargetPort: 3000}}, want: vip + ":3000"},
		{name: "no targetPort", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 3000}}, want: vip + ":3000"},
		{name: "reserved port", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 80, TargetPort: 3000}}, want: container + ":3000"},
		{name: "reserved port, no targetPort", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 443}}, want: container + ":443"},
		{name: "reserved targetPort", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 8080, TargetPort: 80}}, want: container + ":80"},
		{name: "reserved targetPort, 443", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 8443, TargetPort: 443}}, want: container + ":443"},
		{name: "both reserved", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 80, TargetPort: 80}}, want: container + ":80"},
		{name: "second port, reserved targetPort", expose: "http", ports: []types.ServicePort{admin, {Name: "http", Port: 8080, TargetPort: 80}}, want: container + ":80"},
		{name: "reserved targetPort on a port not exposed", expose: "http", ports: []types.ServicePort{{Name: "admin", Port: 8181, TargetPort: 80}, {Name: "http", Port: 8080, TargetPort: 3000}}, want: vip + ":8080"},
		{name: "second port by name", expose: "http", ports: []types.ServicePort{admin, {Name: "http", Port: 8080, TargetPort: 3000}}, want: vip + ":8080"},
		{name: "second port by number", expose: "8080", ports: []types.ServicePort{admin, {Name: "http", Port: 8080, TargetPort: 3000}}, want: vip + ":8080"},
		{name: "second port, reserved", expose: "http", ports: []types.ServicePort{admin, {Name: "http", Port: 80, TargetPort: 3000}}, want: container + ":3000"},
		{name: "second port, no VIP yet", expose: "http", ports: []types.ServicePort{admin, {Name: "http", Port: 8080, TargetPort: 3000}}, noVIP: true, want: container + ":3000"},
		{name: "same number over UDP first", expose: "http", ports: []types.ServicePort{{Name: "quic", Port: 443, TargetPort: 4433, Protocol: "UDP"}, {Name: "http", Port: 443, TargetPort: 3000}}, want: container + ":3000"},
		{name: "instance from before targetPort changed", expose: "http", ports: []types.ServicePort{{Name: "http", Port: 80, TargetPort: 4000}}, own: []types.ServicePort{{Name: "http", Port: 80, TargetPort: 3000}}, want: container + ":3000"},
		{name: "no such port", expose: "gone", ports: []types.ServicePort{{Name: "http", Port: 8080, TargetPort: 3000}}, want: vip + ":8080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := types.Service{
				ID: "svc-1", Namespace: "prod", Name: "docs", Ports: tc.ports,
				Expose:    &types.ServiceExpose{Port: tc.expose, Host: "docs.test"},
				Discovery: &types.ServiceDiscovery{VIP: vip},
			}
			if tc.noVIP {
				svc.Discovery = nil
			}
			st := store.NewTestStore()
			seedService(t, st, svc)
			// The orchestrator publishes the first port's targetPort.
			cache := dataplane.NewCache()
			cache.Set("svc-1", []types.Endpoint{{IP: container, Port: tc.ports[0].TargetPort, Ports: tc.own, Healthy: true}})
			router := ingress.NewRouter()
			c := New(Config{Store: st, Cache: cache, Router: router, ReservedHostPorts: []int{80, 443}})

			c.reconcile(context.Background())
			route, ok := router.Match("docs.test", "/")
			require.True(t, ok, "no route")
			target, ok := c.Resolve(route.Namespace, route.Service, route.Port)
			require.True(t, ok)
			assert.Equal(t, tc.want, target)
		})
	}
}

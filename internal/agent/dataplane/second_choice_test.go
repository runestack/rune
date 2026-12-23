package dataplane

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

// startWithInstances serves id-a from instances listening on the given
// ports, and returns the address the ingress would dial the first one by.
func startWithInstances(t *testing.T, eps ...types.Endpoint) (*Subsystem, string, []types.Endpoint) {
	t.Helper()
	dp, svc := startDraining(t, eps[0].Port, time.Second)
	dp.markFresh()
	for i := range eps {
		own := svc.Ports[0]
		own.TargetPort = eps[i].Port
		eps[i].Ports = []types.ServicePort{own}
	}
	dp.cache.Set("id-a", eps)
	return dp, nameOf(t, dp, eps[0]), eps
}

// nameOf returns the address the ingress dials ep by.
func nameOf(t *testing.T, dp *Subsystem, ep types.Endpoint) string {
	t.Helper()
	dp.proxy.mu.Lock()
	defer dp.proxy.mu.Unlock()
	for _, l := range dp.proxy.listeners {
		return ingressAddr("id-a", l.servicePort, l.gen, ep.IP, itoa(ep.TargetPortFor(l.dial.Load().port)))
	}
	t.Fatal("no listener")
	return ""
}

func refusing(t *testing.T, id string) types.Endpoint {
	return types.Endpoint{InstanceID: id, IP: "127.0.0.1", Port: mustFreePort(t), Healthy: true}
}

func serving(t *testing.T, id string) (types.Endpoint, <-chan net.Conn) {
	port, upstreams := startUpstream(t)
	return types.Endpoint{InstanceID: id, IP: "127.0.0.1", Port: port, Healthy: true}, upstreams
}

func onNode(ep types.Endpoint, node string) types.Endpoint {
	ep.Metadata = map[string]string{metaNodeID: node}
	return ep
}

// The ingress asks for another instance when the one it was given refused.
func TestIngressTargetOther_NamesAnotherInstance(t *testing.T) {
	good, upstreams := serving(t, "serves")
	dp, failed, eps := startWithInstances(t, refusing(t, "refuses"), good)
	for range 20 {
		other, ok := dp.IngressTargetOther(failed)
		require.True(t, ok)
		require.Equal(t, nameOf(t, dp, eps[1]), other)
	}
	other, _ := dp.IngressTargetOther(failed)
	conn, err := dp.DialIngress(context.Background(), other)
	require.NoError(t, err)
	roundTripOn(t, conn, <-upstreams)
	_ = conn.Close()
}

// An instance that isn't healthy is never the other one.
func TestIngressTargetOther_OnlyHealthy(t *testing.T) {
	sick, _ := serving(t, "sick")
	sick.Healthy = false
	dp, failed, eps := startWithInstances(t, refusing(t, "refuses"), sick)
	_, ok := dp.IngressTargetOther(failed)
	assert.False(t, ok, "chose an instance that isn't healthy")

	good, _ := serving(t, "serves")
	dp.cache.Set("id-a", append(eps, withPortOf(eps[0], good)))
	other, ok := dp.IngressTargetOther(failed)
	require.True(t, ok)
	assert.Equal(t, nameOf(t, dp, withPortOf(eps[0], good)), other)
}

// withPortOf gives ep the same service port as like, listening on its own.
func withPortOf(like, ep types.Endpoint) types.Endpoint {
	own := like.Ports[0]
	own.TargetPort = ep.Port
	ep.Ports = []types.ServicePort{own}
	return ep
}

func TestIngressTargetOther_NoneLeft(t *testing.T) {
	dp, failed, _ := startWithInstances(t, refusing(t, "only"))
	_, ok := dp.IngressTargetOther(failed)
	assert.False(t, ok)
	_, ok = dp.IngressTargetOther("10.0.0.7:3000")
	assert.False(t, ok, "not a name the dataplane gave out")
}

// The other instance is chosen as the first was: a local-only service gets
// only another local instance.
func TestIngressTargetOther_KeepsLocality(t *testing.T) {
	dp, svc := startDraining(t, mustFreePort(t), time.Second)
	dp.markFresh()
	local := *svc
	local.Discovery = &types.ServiceDiscovery{LocalityPreference: LocalityLocalOnly}
	require.NoError(t, dp.registerServiceDataplane(&local))
	first := onNode(refusing(t, "first"), "nodeA")
	remote := onNode(refusing(t, "remote"), "nodeB")
	for _, ep := range []*types.Endpoint{&first, &remote} {
		own := svc.Ports[0]
		own.TargetPort = ep.Port
		ep.Ports = []types.ServicePort{own}
	}
	dp.cache.Set("id-a", []types.Endpoint{first, remote})
	_, ok := dp.IngressTargetOther(nameOf(t, dp, first))
	assert.False(t, ok, "chose an instance on another node")
}

// A listener that is closed or replaced gives out no more names.
func TestIngressTargetOther_ClosedListener(t *testing.T) {
	good, _ := serving(t, "serves")
	dp, failed, _ := startWithInstances(t, refusing(t, "refuses"), good)
	dp.proxy.mu.Lock()
	for _, l := range dp.proxy.listeners {
		l.close()
	}
	dp.proxy.mu.Unlock()
	_, ok := dp.IngressTargetOther(failed)
	assert.False(t, ok)
}

// A request is counted once, and each failed dial once. A dial whose request
// ended first is no failure.
func TestDialIngress_Counts(t *testing.T) {
	good, upstreams := serving(t, "serves")
	dp, failed, _ := startWithInstances(t, refusing(t, "refuses"), good)
	before := scrape(t, dp)[apiTotalOK]
	_, err := dp.DialIngress(context.Background(), failed)
	require.Error(t, err)
	other, _ := dp.IngressTargetOther(failed)
	conn, err := dp.DialIngress(context.Background(), other)
	require.NoError(t, err)
	<-upstreams
	_ = conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	old := dialTCP
	dialTCP = func(context.Context, string) (net.Conn, error) { cancel(); return nil, context.Canceled }
	t.Cleanup(func() { dialTCP = old })
	_, err = dp.DialIngress(ctx, failed)
	require.Error(t, err)
	// One that ran out of time while the client still waited did fail.
	expired, stop := context.WithDeadline(context.Background(), time.Now())
	defer stop()
	dialTCP = func(ctx context.Context, _ string) (net.Conn, error) { return nil, ctx.Err() }
	_, err = dp.DialIngress(expired, failed)
	require.Error(t, err)

	got := scrape(t, dp)
	assert.Equal(t, before, got[apiTotalOK], "the second choice counted the request again")
	wantSeries(t, got, `rune_proxy_connections_total{namespace="prod",protocol="tcp",result="dial_failed",service="api"}`, "2")
	wantSeries(t, got, `rune_proxy_connections_total{namespace="prod",protocol="tcp",result="dial_cancelled",service="api"}`, "1")
	assert.EqualValues(t, 0, dp.proxy.Snapshot()[0].Active)
}

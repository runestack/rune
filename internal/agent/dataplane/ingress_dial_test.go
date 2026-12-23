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

// dialThroughIngress returns a connection the ingress would make for one
// request, and the instance's side of it.
func dialThroughIngress(t *testing.T, dp *Subsystem, port int, upstreams <-chan net.Conn) (net.Conn, net.Conn) {
	t.Helper()
	addr, ok := dp.IngressTarget("id-a", port, true)
	require.True(t, ok)
	conn, err := dp.DialIngress(context.Background(), addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, <-upstreams
}

func roundTripOn(t *testing.T, conn, instance net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_ = instance.SetDeadline(time.Now().Add(time.Second))
	_, err := conn.Write([]byte("x"))
	require.NoError(t, err)
	_, err = instance.Read(make([]byte, 1))
	require.NoError(t, err)
}

// A stream through the ingress, such as a WebSocket, gets the same drain as a
// connection to the service's address when its port or service is removed.
func TestDialIngress_DrainedAndCutWithItsService(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, 300*time.Millisecond)
	dp.markFresh()
	conn, instance := dialThroughIngress(t, dp, svc.Ports[0].Port, upstreams)
	roundTripOn(t, conn, instance)

	dp.UnregisterService(svc.ID)
	time.Sleep(100 * time.Millisecond)
	roundTripOn(t, conn, instance) // still draining
	dp.proxy.draining.Wait()
	_, err := conn.Write([]byte("x"))
	assert.Error(t, err, "open after the drain")
}

// The connection is followed in case its instance leaves.
func TestDialIngress_Tracked(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, time.Second)
	dp.markFresh()
	conn, _ := dialThroughIngress(t, dp, svc.Ports[0].Port, upstreams)
	tracked := func() int {
		dp.proxy.withdrawals.mu.Lock()
		defer dp.proxy.withdrawals.mu.Unlock()
		return len(dp.proxy.withdrawals.conns["id-a"])
	}
	assert.Equal(t, 1, tracked())
	assert.EqualValues(t, 1, dp.proxy.Snapshot()[0].Active)
	_ = conn.Close()
	assert.Equal(t, 0, tracked())
	assert.EqualValues(t, 0, dp.proxy.Snapshot()[0].Active)
}

func TestDialIngress_Refuses(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, time.Second)
	dp.markFresh()
	port := svc.Ports[0].Port
	addr, ok := dp.IngressTarget("id-a", port, true)
	require.True(t, ok)

	dp.cache.Set("id-a", nil)
	_, err := dp.DialIngress(context.Background(), addr)
	assert.ErrorIs(t, err, errIngressGone, "an instance that left")

	plain := net.JoinHostPort("127.0.0.1", itoa(target))
	conn, err := dp.DialIngress(context.Background(), plain)
	require.NoError(t, err, "any other address is dialled as it is")
	_ = conn.Close()
	<-upstreams
}

// A listener being closed refuses requests and connections at once, before
// it leaves the list.
func TestIngress_ClosedListenerRefuses(t *testing.T) {
	target, _ := startUpstream(t)
	dp, svc := startDraining(t, target, time.Second)
	dp.markFresh()
	port := svc.Ports[0].Port
	addr, ok := dp.IngressTarget("id-a", port, true)
	require.True(t, ok)

	dp.proxy.mu.Lock()
	for _, l := range dp.proxy.listeners {
		l.close()
	}
	dp.proxy.mu.Unlock()
	_, ok = dp.IngressTarget("id-a", port, false)
	assert.False(t, ok)
	_, err := dp.DialIngress(context.Background(), addr)
	assert.ErrorIs(t, err, errIngressGone)
}

func TestIngressAddr(t *testing.T) {
	for _, ip := range []string{"10.0.0.7", "fd00::7"} {
		addr := ingressAddr("4f0c.id", 8080, 12, ip, "3000")
		dest, ok := parseIngressAddr(addr)
		require.True(t, ok, addr)
		assert.Equal(t, ingressDest{"4f0c.id", 8080, 12, net.JoinHostPort(ip, "3000")}, dest)
	}
	for _, addr := range []string{"10.0.0.7:3000", "0a000007.8080.1.id.other:3000", "zz.8080.1.id.rune-ingress:3000", "0a000007.8080.id.rune-ingress:3000"} {
		_, ok := parseIngressAddr(addr)
		assert.False(t, ok, addr)
	}
}

// The ingress pools connections by address. One made through a listener that
// was since replaced is cut when the old one's drain ends, so the new listener
// must not hand out the same address.
func TestIngressTarget_NewAddressesForAReplacedListener(t *testing.T) {
	target, upstreams := startUpstream(t)
	dp, svc := startDraining(t, target, time.Second)
	dp.markFresh()
	port := svc.Ports[0].Port
	old, ok := dp.IngressTarget("id-a", port, true)
	require.True(t, ok)

	moved := *svc
	moved.Ports = []types.ServicePort{svc.Ports[0]}
	moved.Ports[0].Port = port + 1
	require.NoError(t, dp.registerServiceDataplane(&moved))
	require.NoError(t, dp.registerServiceDataplane(svc))
	current, ok := dp.IngressTarget("id-a", port, true)
	require.True(t, ok)
	assert.NotEqual(t, old, current)
	_, err := dp.DialIngress(context.Background(), old)
	assert.ErrorIs(t, err, errIngressGone)
	conn, err := dp.DialIngress(context.Background(), current)
	require.NoError(t, err)
	_ = conn.Close()
	<-upstreams
}

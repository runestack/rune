package dataplane

import (
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/types"
)

func TestDeniedLog(t *testing.T) {
	var d deniedLog
	now := time.Now()
	allow := func(key string, now time.Time) bool { ok, _ := d.allow(key, now); return ok }
	assert.True(t, allow("a", now))
	assert.False(t, allow("a", now.Add(59*time.Second)), "the same source again")
	assert.True(t, allow("b", now), "another source")

	lines, saidSo := 0, 0
	for i := range 1000 {
		ok, full := d.allow(strconv.Itoa(i), now)
		if ok {
			lines++
		}
		if full {
			saidSo++
		}
	}
	assert.Equal(t, deniedLogMax-2, lines, "a flood of forged sources")
	assert.Equal(t, 1, saidSo, "that some are missing")

	later := now.Add(time.Minute)
	assert.True(t, allow("a", later), "a minute later")
	for i := range 1000 {
		if _, full := d.allow(strconv.Itoa(i), later); full {
			saidSo++
		}
	}
	assert.Equal(t, 2, saidSo, "again in the next minute")
}

func TestRecordDenied(t *testing.T) {
	logger := log.NewTestLogger()
	service := types.NamespacedName{Namespace: "prod", Name: "db"}
	l := &listener{log: logger, metrics: newMetrics(), service: service}
	noMatch := policy.Result{
		Decision: policy.DecisionDeny, Direction: policy.DirectionIngress, Reason: policy.ReasonDeniedNoMatch,
		OtherNamespace: types.NamespacedName{Namespace: "other", Name: "web"},
	}
	wrongPort := policy.Result{Decision: policy.DecisionDeny, Direction: policy.DirectionIngress, Reason: policy.ReasonDeniedPort}
	for range 3 {
		l.recordDenied(noMatch, net.ParseIP("172.17.0.5"), "udp")
	}
	require.Len(t, logger.GetEntries(), 1, "the same again goes to debug, which this logger leaves out")
	first := logger.GetEntries()[0]
	assert.Equal(t, log.WarnLevel, first.Level)
	// Whole, as "namespace: other" alone would let in every service there.
	assert.Contains(t, fmt.Sprint(first.Fields), "{service: web, namespace: other}")
	assert.Contains(t, fmt.Sprint(first.Fields), "{protocol udp}")

	l.recordDenied(noMatch, net.ParseIP("172.17.0.6"), "udp")
	assert.Len(t, logger.GetEntries(), 2, "another source")
	l.recordDenied(wrongPort, net.ParseIP("172.17.0.5"), "tcp")
	assert.Len(t, logger.GetEntries(), 3, "another reason")

	logger.ClearEntries()
	for i := range 100 {
		l.recordDenied(noMatch, net.IPv4(10, 0, 0, byte(i)), "udp")
	}
	entries := logger.GetEntries()
	require.Len(t, entries, deniedLogMax-3+1)
	assert.Contains(t, entries[len(entries)-1].Message, "rune_policy_drops_total")

	// The metric has every one of them, logged or not.
	drops, denied := counters(t, l.metrics)
	assert.Equal(t, map[string]float64{"no_matching_rule": 104, "port_not_allowed": 1}, drops)
	assert.Equal(t, map[string]float64{"udp": 104, "tcp": 1}, denied)
}

// counters returns the refusals by reason, and the refused connections by
// protocol.
func counters(t *testing.T, m *Metrics) (drops, denied map[string]float64) {
	t.Helper()
	by := func(c prometheus.Collector, label string) map[string]float64 {
		reg := prometheus.NewRegistry()
		require.NoError(t, reg.Register(c))
		families, err := reg.Gather()
		require.NoError(t, err)
		out := map[string]float64{}
		for _, f := range families {
			for _, metric := range f.GetMetric() {
				for _, l := range metric.GetLabel() {
					if l.GetName() == label {
						out[l.GetValue()] += metric.GetCounter().GetValue()
					}
				}
			}
		}
		return out
	}
	return by(m.PolicyDrops, "reason"), by(m.ConnectionsTotal, "protocol")
}

// A refused datagram counts as one, as a refused connection does.
func TestPolicyIngress_RefusedByProtocol(t *testing.T) {
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			dp := startDataplane(t)
			port := mustFreePort(t)
			require.NoError(t, dp.RegisterService(&types.Service{
				ID: "api", Name: "api", Namespace: "prod",
				Ports:     []types.ServicePort{{Port: port, TargetPort: 1, Protocol: proto}},
				Discovery: &types.ServiceDiscovery{VIP: "ignored-in-dev"},
				NetworkPolicy: &types.ServiceNetworkPolicy{Ingress: []types.IngressRule{
					{From: []types.NetworkPolicyPeer{{CIDR: "10.0.0.0/24"}}},
				}},
			}))
			publishEndpoint(t, dp, "api", "127.0.0.1", 1)
			require.True(t, waitForCache(dp, "api", 1, 2*time.Second))

			conn, err := net.Dial(proto, net.JoinHostPort("127.0.0.1", itoa(port)))
			require.NoError(t, err)
			defer conn.Close()
			_, _ = conn.Write([]byte("ping"))
			require.Eventually(t, func() bool {
				_, denied := counters(t, dp.metrics)
				return denied[proto] == 1 && len(denied) == 1
			}, 2*time.Second, 10*time.Millisecond)
		})
	}
}

// The ingress asks for each request, so a stale watch would otherwise log a
// warning for every one.
func TestStaleWatchLoggedOnceAMinute(t *testing.T) {
	logger := log.NewTestLogger()
	l := &listener{log: logger, metrics: newMetrics(), fresh: func() bool { return false }}
	for range 50 {
		assert.False(t, l.admit(net.IPv4(127, 0, 0, 1), net.IPv4(127, 0, 0, 1)))
	}
	assert.Len(t, logger.GetEntries(), 1)
}

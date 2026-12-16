package dataplane

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/runestack/rune/pkg/types"
)

// Metrics holds the dataplane's Prometheus collectors. The set is
// allocated per Subsystem so multiple subsystems in tests don't fight
// over the global registry; production wires the set into the
// runed-level registry via Register.
//
// service is the service's name, so every metric that has it also has
// namespace. Counters outlive their service: deleting one would reset
// rate() for a service recreated under the same name. ConnectionsActive
// does too, because connections still draining decrement it after the
// service is gone; it returns to 0 by itself. serviceGauges owns the other
// per-service gauges.
type Metrics struct {
	ConnectionsActive *prometheus.GaugeVec   // {service,namespace,protocol}
	ConnectionsTotal  *prometheus.CounterVec // {service,namespace,protocol,result}
	EndpointHealth    *prometheus.GaugeVec   // {service,namespace} = endpoint count, regardless of health
	WatchLag          prometheus.Gauge       // seconds since last watch event
	ListenersOpen     *prometheus.GaugeVec   // {service,namespace,protocol}
	PolicyDrops       *prometheus.CounterVec // {service,namespace,policy,direction,reason}
	PolicySrcUnknown  *prometheus.CounterVec // {service,namespace}
	PolicyAllows      *prometheus.CounterVec // {service,namespace,policy}
	PolicyRules       *prometheus.GaugeVec   // {service,namespace} -> ingress+egress rule count
	PolicyLastSeq     *prometheus.GaugeVec   // {service,namespace} -> last refresh timestamp (unix seconds)
	LocalInstances    prometheus.Gauge       // size of LocalInstances table
}

func newMetrics() *Metrics {
	return &Metrics{
		ConnectionsActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rune_proxy_connections_active",
			Help: "Active proxy connections by service and protocol.",
		}, []string{"service", "namespace", "protocol"}),
		ConnectionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rune_proxy_connections_total",
			Help: "Total proxy connection attempts by service, protocol, and outcome.",
		}, []string{"service", "namespace", "protocol", "result"}),
		EndpointHealth: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rune_proxy_endpoint_health",
			Help: "Number of endpoints last seen for a service (regardless of health).",
		}, []string{"service", "namespace"}),
		WatchLag: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "rune_proxy_watch_lag_seconds",
			Help: "Seconds since the last successful OrderedLog watch event.",
		}),
		ListenersOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rune_proxy_listeners_open",
			Help: "Open per-VIP proxy listeners by service and protocol.",
		}, []string{"service", "namespace", "protocol"}),
		PolicyDrops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rune_policy_drops_total",
			Help: "Connections rejected by network policy. service/namespace are the destination; policy is the service whose rules denied (the source, for egress).",
		}, []string{"service", "namespace", "policy", "direction", "reason"}),
		PolicySrcUnknown: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rune_policy_source_unidentified_total",
			Help: "Connections whose source IP resolved to no service identity, so egress rules were not applied. A non-zero baseline is normal (ingress controller and host-originated dials have no instance identity); a rise means instance identity has stopped resolving and egress is silently unenforced.",
		}, []string{"service", "namespace"}),
		PolicyAllows: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rune_policy_allows_total",
			Help: "Connections explicitly allowed by network policy.",
		}, []string{"service", "namespace", "policy"}),
		PolicyRules: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rune_policy_rules",
			Help: "Number of compiled ingress+egress rules currently active for a service.",
		}, []string{"service", "namespace"}),
		PolicyLastSeq: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "rune_policy_last_seq",
			Help: "Unix timestamp (seconds) of the last successful policy refresh per service. Operators use this to detect stale agents; in v1 the value is the registration time on the agent (no separate policy/ keyspace yet).",
		}, []string{"service", "namespace"}),
		LocalInstances: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "rune_policy_local_instances",
			Help: "Size of the agent's LocalInstances IP -> identity table.",
		}),
	}
}

// Register attaches every collector to reg. Idempotent failures
// (AlreadyRegistered) are tolerated so the agent can re-register
// after a controlled restart.
func (m *Metrics) Register(reg prometheus.Registerer) error {
	for _, c := range []prometheus.Collector{
		m.ConnectionsActive, m.ConnectionsTotal, m.EndpointHealth,
		m.WatchLag, m.ListenersOpen,
		m.PolicyDrops, m.PolicySrcUnknown, m.PolicyAllows, m.PolicyRules, m.PolicyLastSeq, m.LocalInstances,
	} {
		if err := reg.Register(c); err != nil {
			if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
				return err
			}
		}
	}
	return nil
}

func (m *Metrics) incActive(svc types.NamespacedName, proto string) {
	m.ConnectionsActive.WithLabelValues(svc.Name, svc.Namespace, proto).Inc()
}
func (m *Metrics) decActive(svc types.NamespacedName, proto string) {
	m.ConnectionsActive.WithLabelValues(svc.Name, svc.Namespace, proto).Dec()
}
func (m *Metrics) incTotal(svc types.NamespacedName, proto, res string) {
	m.ConnectionsTotal.WithLabelValues(svc.Name, svc.Namespace, proto, res).Inc()
}
func (m *Metrics) setWatchLag(s float64) { m.WatchLag.Set(s) }

func (m *Metrics) incPolicyDrop(svc types.NamespacedName, pol, direction, reason string) {
	m.PolicyDrops.WithLabelValues(svc.Name, svc.Namespace, pol, direction, reason).Inc()
}
func (m *Metrics) incPolicySrcUnknown(svc types.NamespacedName) {
	m.PolicySrcUnknown.WithLabelValues(svc.Name, svc.Namespace).Inc()
}
func (m *Metrics) incPolicyAllow(svc types.NamespacedName, pol string) {
	m.PolicyAllows.WithLabelValues(svc.Name, svc.Namespace, pol).Inc()
}
func (m *Metrics) setLocalInstances(n int) { m.LocalInstances.Set(float64(n)) }

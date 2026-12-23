package policy

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/runestack/rune/pkg/types"
)

func TestServicePeerNamespace(t *testing.T) {
	other := types.NamespacedName{Namespace: "other", Name: "web"}
	for _, tc := range []struct {
		name      string
		own       string // the policy's
		peer      types.NetworkPolicyPeer
		service   string // the one connecting, or connected to
		namespace string
		want      Decision
		hint      types.NamespacedName
	}{
		{"none given, own namespace", "prod", types.NetworkPolicyPeer{Service: "web"}, "web", "prod", DecisionAllow, types.NamespacedName{}},
		{"none given, another namespace", "prod", types.NetworkPolicyPeer{Service: "web"}, "web", "other", DecisionDeny, other},
		{"none given, another service", "prod", types.NetworkPolicyPeer{Service: "web"}, "api", "other", DecisionDeny, types.NamespacedName{}},
		{"none given, policy in the default one", "", types.NetworkPolicyPeer{Service: "web"}, "web", "default", DecisionAllow, types.NamespacedName{}},
		{"none given, caller's unknown", "prod", types.NetworkPolicyPeer{Service: "web"}, "web", "", DecisionDeny, types.NamespacedName{}},
		{"given", "prod", types.NetworkPolicyPeer{Service: "web", Namespace: "other"}, "web", "other", DecisionAllow, types.NamespacedName{}},
		{"given, own namespace", "prod", types.NetworkPolicyPeer{Service: "web", Namespace: "other"}, "web", "prod", DecisionDeny, types.NamespacedName{}},
		{"any", "prod", types.NetworkPolicyPeer{Service: "web", Namespace: "*"}, "web", "other", DecisionAllow, types.NamespacedName{}},
		{"any, another service", "prod", types.NetworkPolicyPeer{Service: "web", Namespace: "*"}, "api", "other", DecisionDeny, types.NamespacedName{}},
		{"every service", "prod", types.NetworkPolicyPeer{Namespace: "*"}, "api", "other", DecisionAllow, types.NamespacedName{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peers := []types.NetworkPolicyPeer{tc.peer}
			c := Compile(mkSvc("db", tc.own, &types.ServiceNetworkPolicy{
				Ingress: []types.IngressRule{{From: peers}},
				Egress:  []types.EgressRule{{To: peers}},
			}))
			in := c.EvaluateIngress(PeerInfo{
				IP: net.ParseIP("172.17.0.5"), SameNode: true,
				Identity: &types.InstanceIdentity{Service: tc.service, Namespace: tc.namespace},
			}, 80, "tcp")
			out := c.EvaluateEgress(EgressTarget{Service: tc.service, Namespace: tc.namespace, Port: 80}, "tcp")
			for _, r := range []Result{in, out} {
				assert.Equal(t, tc.want, r.Decision, r.Direction)
				assert.Equal(t, tc.hint, r.OtherNamespace, r.Direction)
			}
		})
	}

	// A caller that isn't a known service stays out of "every service" too.
	c := Compile(mkSvc("db", "prod", &types.ServiceNetworkPolicy{
		Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{Namespace: "*"}}}},
	}))
	assert.Equal(t, DecisionDeny, c.EvaluateIngress(PeerInfo{IP: net.ParseIP("172.17.0.5")}, 80, "tcp").Decision)
}

// The hint is only right if the namespace is what kept the service out.
func TestOtherNamespaceNeedsThePort(t *testing.T) {
	c := Compile(mkSvc("db", "prod", &types.ServiceNetworkPolicy{
		Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{Service: "web"}}, Ports: []string{"81"}}},
		Egress:  []types.EgressRule{{To: []types.NetworkPolicyPeer{{Service: "web"}}, Ports: []string{"81"}}},
	}))
	in := c.EvaluateIngress(PeerInfo{SameNode: true, Identity: &types.InstanceIdentity{Service: "web", Namespace: "other"}}, 80, "tcp")
	out := c.EvaluateEgress(EgressTarget{Service: "web", Namespace: "other", Port: 80}, "tcp")
	assert.Empty(t, in.OtherNamespace)
	assert.Empty(t, out.OtherNamespace)
}

func TestExplain_PeerNamespace(t *testing.T) {
	out := Compile(mkSvc("db", "prod", &types.ServiceNetworkPolicy{
		Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{Service: "web"}, {Service: "jobs", Namespace: "*"}}}},
	})).Explain()
	assert.Equal(t, []string{"service=web ns=prod scope=same-node", "service=jobs ns=* scope=same-node"}, out.Ingress[0].Peers)
}

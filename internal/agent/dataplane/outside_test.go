package dataplane

import (
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/types"
)

func TestEvaluatePolicy_WhoIsCheckedForBeingOutside(t *testing.T) {
	dp := startDataplane(t)
	checked := 0
	dp.outside = func(net.IP) (bool, error) { checked++; return false, errors.New("no route") }
	dp.localInstances.Apply(types.LocalInstances{NodeID: "nodeA", Instances: map[string]types.InstanceIdentity{
		"172.17.0.5": {InstanceID: "web-0", Service: "web", Namespace: "prod"},
	}})
	dp.syncPolicy(&types.Service{ID: "id-w", Name: "web", Namespace: "prod"})
	dp.syncPolicy(&types.Service{ID: "id-a", Name: "api", Namespace: "prod"})

	res := dp.evaluatePolicy("id-a", net.ParseIP("172.17.0.5"), net.ParseIP("10.96.0.2"), 8080, "udp")
	assert.NotEqual(t, policy.DecisionDeny, res.Decision, "a known container")
	assert.Zero(t, checked, "a known container needs no check")

	res = dp.evaluatePolicy("id-a", net.ParseIP("198.51.100.1"), net.ParseIP("10.96.0.2"), 8080, "udp")
	assert.Equal(t, policy.DecisionDeny, res.Decision, "when the check fails")
	assert.Equal(t, policy.ReasonDeniedOriginUnknown, res.Reason)
	assert.EqualError(t, res.Err, "no route")
	assert.Equal(t, 1, checked)
}

func TestRecordDenied_OutsideTheNode(t *testing.T) {
	logger := log.NewTestLogger()
	l := &listener{log: logger, metrics: newMetrics(), service: types.NamespacedName{Namespace: "prod", Name: "db"}}
	for range 3 {
		l.recordDenied(policy.Result{Decision: policy.DecisionDeny, Reason: policy.ReasonDeniedOutsideNode}, net.ParseIP("198.51.100.1"), "udp")
	}
	entries := logger.GetEntries()
	require.Len(t, entries, 1, "one line for the same caller")
	assert.Equal(t, log.WarnLevel, entries[0].Level)
	assert.Contains(t, fmt.Sprint(entries[0].Fields), "cidr: 198.51.100.1/32")
	assert.Contains(t, fmt.Sprint(entries[0].Fields), "{service db}")
}

func TestRecordDenied_OriginUnknown(t *testing.T) {
	logger := log.NewTestLogger()
	l := &listener{log: logger, metrics: newMetrics(), service: types.NamespacedName{Namespace: "prod", Name: "db"}}
	l.recordDenied(policy.Result{
		Decision: policy.DecisionDeny, Reason: policy.ReasonDeniedOriginUnknown, Err: errors.New("no route to it"),
	}, net.ParseIP("172.17.0.5"), "tcp")
	entries := logger.GetEntries()
	require.Len(t, entries, 1)
	assert.Equal(t, "refused a caller: can't tell whether it is on this node", entries[0].Message)
	assert.Contains(t, fmt.Sprint(entries[0].Fields), "no route to it")
	assert.NotContains(t, fmt.Sprint(entries[0].Fields), "cidr", "the rule would shut out the service's other callers")
}

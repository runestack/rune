package dataplane

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

type unreadableServices struct{ store.Store }

func (unreadableServices) Get(context.Context, types.ResourceType, string, string, interface{}) error {
	return errors.New("disk error")
}

// A container can outlive its service if it failed to stop. Nothing is left
// to say what it may dial, so it may dial nothing.
func TestEvaluatePolicy_SourceWithNoService(t *testing.T) {
	const sourceIP = "127.0.0.9" // on this node, unlike most made-up addresses
	source := types.InstanceIdentity{InstanceID: "web-0", Namespace: "prod", Service: "web"}
	for _, tc := range []struct {
		name       string
		identity   *types.InstanceIdentity
		stored     bool // the service exists, but its event hasn't arrived
		unreadable bool
		registered bool
		want       policy.Reason // why it is denied; empty if it isn't
	}{
		{name: "its service is gone", identity: &source, want: policy.ReasonDeniedSourceGone},
		{name: "the store can't be read", identity: &source, stored: true, unreadable: true, want: policy.ReasonDeniedSourceGone},
		{name: "its service is new", identity: &source, stored: true, want: policy.ReasonDeniedNoMatch},
		{name: "its service is registered, so the store isn't read", identity: &source, registered: true, unreadable: true, want: policy.ReasonDeniedNoMatch},
		{name: "a container without a namespace label", identity: &types.InstanceIdentity{InstanceID: "web-0", Service: "web"}},
		{name: "not a container of ours"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewTestStore()
			if tc.stored {
				require.NoError(t, st.Create(context.Background(), types.ResourceTypeService, "prod", "web", webService(t, "web-id")))
			}
			var dpStore store.Store = st
			if tc.unreadable {
				dpStore = unreadableServices{st}
			}
			dp, err := New(Config{OrderedLog: newTestOlog(t), Store: dpStore, Mode: ModeDev, Node: StaticNodeID("nodeA")})
			require.NoError(t, err)
			dp.syncPolicy(&types.Service{ID: "api-id", Name: "api", Namespace: "prod"})
			if tc.registered {
				dp.syncPolicy(webService(t, "web-id"))
			}
			if tc.identity != nil {
				dp.localInstances.Apply(types.LocalInstances{NodeID: "nodeA", Instances: map[string]types.InstanceIdentity{sourceIP: *tc.identity}})
			}

			res := dp.evaluatePolicy("api-id", net.ParseIP(sourceIP), net.ParseIP("10.96.0.1"), 8080, "tcp")
			if tc.want == "" {
				assert.NotEqual(t, policy.DecisionDeny, res.Decision)
				return
			}
			assert.Equal(t, policy.DecisionDeny, res.Decision)
			assert.Equal(t, tc.want, res.Reason)
			assert.Equal(t, policy.DirectionEgress, res.Direction)
			assert.Equal(t, types.NamespacedName{Namespace: "prod", Name: "web"}, res.PolicyOwner)
		})
	}
}

package dataplane

import (
	"math/rand"

	"github.com/runestack/rune/pkg/types"
)

// LocalityPreference values mirror Service.Discovery.LocalityPreference.
const (
	LocalityNone        = ""
	LocalityPreferLocal = "prefer-local"
	LocalityLocalOnly   = "local-only"

	// metaNodeID is the conventional Endpoint.Metadata key the
	// orchestrator (RUNE-063) will populate with the node ID hosting
	// the underlying instance. The dataplane treats a missing key as
	// "remote" — locality selection is best-effort, never fails open.
	metaNodeID = "node_id"
)

// selectEndpoint picks one endpoint from healthy according to pref +
// localNodeID. Returns the chosen endpoint and ok=false if the policy
// produced an empty candidate set (caller fails closed).
//
// Selection inside the candidate set is uniform random; weighted
// selection is reserved for a future iteration where Endpoint.Metadata
// carries an explicit "weight". For now all healthy endpoints are
// equally weighted.
func selectEndpoint(healthy []types.Endpoint, pref string, localNodeID string) (types.Endpoint, bool) {
	if len(healthy) == 0 {
		return types.Endpoint{}, false
	}
	switch pref {
	case LocalityLocalOnly:
		local := filterLocal(healthy, localNodeID)
		if len(local) == 0 {
			return types.Endpoint{}, false
		}
		return pick(local), true
	case LocalityPreferLocal:
		local := filterLocal(healthy, localNodeID)
		if len(local) > 0 {
			return pick(local), true
		}
		return pick(healthy), true
	default: // LocalityNone or unknown
		return pick(healthy), true
	}
}

// Pick chooses a healthy endpoint of serviceID, as the service's VIP would.
func (c *Cache) Pick(serviceID, pref, localNodeID string) (types.Endpoint, bool) {
	healthy, _ := c.Healthy(serviceID)
	return selectEndpoint(healthy, pref, localNodeID)
}

func filterLocal(eps []types.Endpoint, nodeID string) []types.Endpoint {
	if nodeID == "" {
		return nil
	}
	out := make([]types.Endpoint, 0, len(eps))
	for _, e := range eps {
		if e.Metadata != nil && e.Metadata[metaNodeID] == nodeID {
			out = append(out, e)
		}
	}
	return out
}

// pick runs on every connection's own goroutine. The package-level source is
// safe for that; a rand.Rand is not.
func pick(eps []types.Endpoint) types.Endpoint {
	return eps[rand.Intn(len(eps))] //nolint:gosec // G404: load balancing, not security
}

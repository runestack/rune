package startup

import (
	"testing"

	"github.com/runestack/rune/internal/agent"
	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/api/server"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// The API server is told that nothing serves public addresses exactly if this
// node runs no ingress.
func TestServerOptions_NoIngressWithoutTheEdgeRole(t *testing.T) {
	labeled := agent.Identity{Labels: map[string]string{types.LabelNodeRole: "edge"}}
	for _, tc := range []struct {
		identity agent.Identity
		role     string
		want     bool
	}{
		{role: "", want: true},
		{role: "worker", want: true},
		{role: "edge", want: false},
		{role: "worker,edge", want: false},
		{identity: labeled, want: false},
		{identity: labeled, role: "worker", want: true},
	} {
		opts := server.DefaultOptions()
		for _, opt := range buildServerOptions("", "", store.NewTestStore(), &config.Config{}, log.NewTestLogger(), "n1", nodeLabels(tc.identity, tc.role), nil, nil, nil, nil) {
			opt(opts)
		}
		require.Equal(t, tc.want, opts.NoIngress, "%+v", tc)
	}
}

package cmd

import (
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func exposedService(name, host string) *types.Service {
	return &types.Service{Name: name, Namespace: "prod", Expose: &types.ServiceExpose{
		Host: host, Port: "80", TLS: &types.ExposeServiceTLS{Auto: true},
	}}
}

func TestIngressWarnings(t *testing.T) {
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.services["service/prod/db"] = &types.Service{Name: "db", Namespace: "prod"}
	require.Empty(t, r.ingressWarnings(&client.Plan{NoIngress: true}), "nothing is exposed")

	r.payloads.services["service/prod/web"] = exposedService("web", "web.example.com")
	r.payloads.services["service/prod/api"] = exposedService("api", "api.example.com")
	require.Empty(t, r.ingressWarnings(&client.Plan{}), "an edge node, or a server too old to say")

	warns := r.ingressWarnings(&client.Plan{NoIngress: true})
	require.Len(t, warns, 1, "one warning, however many services are exposed")
	require.Contains(t, warns[0], "no node has the edge role")
	require.Contains(t, warns[0], "https://api.example.com, https://web.example.com.")
	require.Contains(t, warns[0], "/etc/rune/runefile.toml")
}

func TestExternalColumn(t *testing.T) {
	svc := exposedService("web", "web.example.com")
	require.Equal(t, "https://web.example.com", externalColumn(svc))
	svc.ExposeUnserved = true
	require.Equal(t, "not served", externalColumn(svc))
	require.Equal(t, "-", externalColumn(&types.Service{Name: "db"}))
}

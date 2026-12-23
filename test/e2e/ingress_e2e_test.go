//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json"
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
	"github.com/stretchr/testify/require"
)

// The server stores services under generated IDs, so output that shows the
// ID instead of the name only shows up against a real server.
func TestGetIngress_ShowsServiceNames(t *testing.T) {
	c := harness.New(t)
	for release, manifest := range map[string]string{"web": `
service:
  name: web
  image: nginx:alpine
  scale: 0
  ports:
    - {name: http, port: 80}
  expose:
    host: shop.example.com
    port: "80"
`, "internal": `
service:
  name: internal
  image: nginx:alpine
  scale: 0
`} {
		c.CLI.MustRun(t, "cast", writeManifest(t, manifest), "--yes", "--release", release)
	}

	type row struct{ Service, ServiceID string }
	var list []row
	require.NoError(t, json.Unmarshal([]byte(c.CLI.MustRun(t, "get", "ingress", "-o", "json").Stdout), &list))
	require.Len(t, list, 1)
	require.Equal(t, "web", list[0].Service)
	require.NotEmpty(t, list[0].ServiceID)
	require.NotEqual(t, "web", list[0].ServiceID)

	var one row
	require.NoError(t, json.Unmarshal([]byte(c.CLI.MustRun(t, "get", "ingress", "web", "-o", "json").Stdout), &one))
	require.Equal(t, list[0], one)

	table := c.CLI.MustRun(t, "get", "ingress").Stdout
	require.Regexp(t, `(?m)^default +web +shop\.example\.com`, table)
	require.Contains(t, c.CLI.MustRun(t, "get", "ingress", "web").Stdout, "service:   default/web\n")

	refused := c.CLI.Run(t, "get", "ingress", "internal")
	require.NotZero(t, refused.ExitCode)
	require.True(t, refused.Contains("service default/internal is not exposed"), refused.String())
}

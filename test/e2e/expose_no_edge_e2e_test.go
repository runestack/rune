//go:build e2e
// +build e2e

package e2e

import (
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
	"github.com/stretchr/testify/require"
)

// A server without the edge role serves no public address, and the CLI says so
// instead of showing one.
func TestExposeWithoutEdgeRole(t *testing.T) {
	file := writeManifest(t, `
service:
  name: web
  image: nginx:alpine
  scale: 0
  ports:
    - name: http
      port: 80
  expose:
    host: web.example.com
    port: "80"
`)
	const warning, url = "no node has the edge role", "http://web.example.com"

	for _, tc := range []struct {
		role   string
		served bool
	}{{"edge", true}, {"worker", false}} {
		t.Run(tc.role, func(t *testing.T) {
			c := harness.New(t, harness.WithRunefileExtra("[node]\nrole = \""+tc.role+"\"\n"))
			for _, args := range [][]string{{"cast", file, "--dry-run"}, {"cast", file, "--yes"}} {
				res := c.CLI.MustRun(t, args...)
				require.Equal(t, !tc.served, res.Contains(warning), res.String())
			}

			list := c.CLI.MustRun(t, "get", "services")
			require.Equal(t, tc.served, list.Contains(url), list.String())
			require.Equal(t, !tc.served, list.Contains("not served"), list.String())

			ingress := c.CLI.MustRun(t, "get", "ingress")
			require.Equal(t, !tc.served, ingress.Contains("web.example.com (not served)"), ingress.String())

			desc := c.CLI.MustRun(t, "describe", "service", "web")
			require.True(t, desc.Contains(url), desc.String())
			require.Equal(t, !tc.served, desc.Contains(warning), desc.String())
		})
	}
}

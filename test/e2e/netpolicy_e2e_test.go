//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
)

// The server stores services under generated IDs, so output that shows the
// ID instead of the name only shows up against a real server.
func TestNetpolicy_ShowsServiceNames(t *testing.T) {
	ctx := harness.New(t)
	spec := filepath.Join(t.TempDir(), "api.yaml")
	if err := os.WriteFile(spec, []byte(`
service:
  name: api
  namespace: default
  image: nginx:alpine
  scale: 0
  ports:
    - {name: http, port: 8080}
  networkPolicy:
    ingress:
      - from: [{service: web}]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx.CLI.MustRun(t, "cast", spec, "--detach", "--release", "netpolicy-e2e")

	if out := ctx.CLI.MustRun(t, "get", "netpolicy", "api").Stdout; !strings.Contains(out, "service: default/api\npolicy:  default/api\n") {
		t.Errorf("explain output:\n%s", out)
	}
	if out := ctx.CLI.MustRun(t, "get", "netpolicy").Stdout; !strings.Contains(out, " api ") {
		t.Errorf("table:\n%s", out)
	}
	var got struct{ ServiceID, Service, Policy string }
	if err := json.Unmarshal([]byte(ctx.CLI.MustRun(t, "get", "netpolicy", "api", "-o", "json").Stdout), &got); err != nil {
		t.Fatal(err)
	}
	if got.Service != "api" || got.Policy != "default/api" || got.ServiceID == "" || got.ServiceID == "api" {
		t.Errorf("json: %+v", got)
	}
}

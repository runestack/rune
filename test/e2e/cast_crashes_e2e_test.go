//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
)

// A service that keeps crashing holds up the cast until it times out. Its last
// output must be shown, and not again for every new instance.
func TestCast_ShowsWhyAServiceCrashes(t *testing.T) {
	harness.RequireDocker(t)
	ctx := harness.New(t)
	// The server stops before it would remove the containers.
	cleanUp := func(release string) {
		t.Cleanup(func() { ctx.CLI.Run(t, "release", "delete", release, "--yes") })
	}
	cast := func(name, script string) harness.Result {
		cleanUp(name)
		file := filepath.Join(t.TempDir(), name+".yaml")
		content := fmt.Sprintf(`service:
  name: %s
  image: alpine:latest
  imagePull: missing
  scale: 1
  command: /bin/sh
  args: ["-c", %q]
  health:
    readiness: {type: exec, command: ["true"], initialDelaySeconds: 3, intervalSeconds: 1}
`, name, script)
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return ctx.CLI.Run(t, "cast", file, "--release", name, "--timeout", "20s")
	}

	r := cast("cast-crash", "echo starting; echo Permission denied >&2; exit 1")
	if r.Succeeded() || r.Count("Permission denied") != 1 || r.Count("crashed. Its last output:") != 1 {
		t.Errorf("want the crash shown once:\n%s", r)
	}
	if more := regexp.MustCompile(`For more: rune (logs \S+ -n \S+)`).FindStringSubmatch(r.Stdout); more == nil {
		t.Errorf("no command for more:\n%s", r)
	} else if logs := ctx.CLI.Run(t, strings.Fields(more[1])...); !logs.Contains("Permission denied") {
		t.Errorf("the command shows nothing:\n%s", logs)
	}
	if r := cast("cast-exit", "echo all done"); r.Succeeded() || !r.Contains("exited. Its last output:") || !r.Contains("all done") {
		t.Errorf("want the exit shown:\n%s", r)
	}

	// The rollback stops the healthy service, which must not look like a crash.
	file := filepath.Join(t.TempDir(), "atomic.yaml")
	if err := os.WriteFile(file, []byte(`services:
  - name: cast-fine
    image: alpine:latest
    imagePull: missing
    scale: 1
    command: /bin/sh
    args: ["-c", "echo fine; exec sleep 60"]
    health:
      readiness: {type: exec, command: ["true"], initialDelaySeconds: 1, intervalSeconds: 1}
  - name: cast-no-start
    image: alpine:latest
    imagePull: missing
    scale: 1
    command: /no-such-command
    dependencies:
      - cast-fine
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanUp("cast-atomic")
	r = ctx.CLI.Run(t, "cast", file, "--release", "cast-atomic", "--atomic", "--timeout", "50s")
	if r.Succeeded() || !r.Contains("release verify: ") || !r.Contains("stat /no-such-command") || r.Contains("✗ cast-fine") {
		t.Errorf("want the reason why cast-no-start failed, and only that:\n%s", r)
	}
	if r := cast("cast-healthy", "echo fine; sleep 60"); !r.Succeeded() || r.Contains("fine") || r.Contains("✗") {
		t.Errorf("want nothing shown for a healthy service:\n%s", r)
	}
}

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

// A service that keeps crashing holds up the cast until it times out. Why must be
// shown, and not again for every new instance.
func TestCast_ShowsWhyAServiceCrashes(t *testing.T) {
	harness.RequireDocker(t)
	ctx := harness.New(t)
	// The server stops before it would remove the containers.
	cleanUp := func(release string) {
		t.Cleanup(func() { ctx.CLI.Run(t, "release", "delete", release, "--yes") })
	}
	write := func(name, script string) string {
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
		return file
	}
	cast := func(name, script string) harness.Result {
		return ctx.CLI.Run(t, "cast", write(name, script), "--release", name, "--timeout", "15s")
	}

	cleanUp("cast-crash")
	r := cast("cast-crash", "echo Permission denied >&2; exit 3")
	if r.Succeeded() || r.Count("its container exited with code 3") != 1 || r.Contains("Permission denied") {
		t.Errorf("want the crash shown once:\n%s", r)
	}
	if more := regexp.MustCompile(`: rune (logs \S+ -n \S+)`).FindStringSubmatch(r.Stdout); more == nil {
		t.Errorf("no command for more:\n%s", r)
	} else if logs := ctx.CLI.Run(t, strings.Fields(more[1])...); !logs.Contains("Permission denied") {
		t.Errorf("the command shows nothing:\n%s", logs)
	}

	// The version before it still crashes while this one is cast.
	if r := cast("cast-crash", "exit 4"); r.Succeeded() || r.Contains("with code 3") || r.Count("with code 4") != 1 {
		t.Errorf("want only the new version's crash:\n%s", r)
	}
	// Nothing changes, so it is the same version that crashes.
	if r := cast("cast-crash", "exit 4"); r.Succeeded() || r.Count("with code 4") != 1 {
		t.Errorf("want the crash shown again:\n%s", r)
	}

	// The right to list instances is enough, which every CI token has.
	cleanUp("cast-ci")
	ci := pinnedCastToken(t, ctx, "ci", "default")
	r = ci.Run(t, "cast", write("cast-ci", "exit 5"), "--release", "cast-ci", "--timeout", "10s")
	if r.Succeeded() || r.Contains("no permission") || r.Count("with code 5") != 1 {
		t.Errorf("want the crash shown to a CI token:\n%s", r)
	}
	if r := ci.Run(t, "get", "events", "-n", "default"); r.Succeeded() {
		t.Errorf("want all events to stay closed to it:\n%s", r)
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
	cleanUp("cast-healthy")
	if r := cast("cast-healthy", "sleep 60"); !r.Succeeded() || r.Contains("✗") {
		t.Errorf("want nothing shown for a healthy service:\n%s", r)
	}
}

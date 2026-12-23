//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
)

// CI looks at the exit code of a dry run, so it has to be that of the cast.
func TestCastDryRun_FailsIfTheCastWouldBeRefused(t *testing.T) {
	cli := harness.New(t).CLI
	configmap := func(name string) string {
		return "configmap:\n  name: " + name + "\n  data:\n    - key: k\n      value: v\n"
	}
	both, one := writeManifest(t, configmap("a")+"---\n"+configmap("b")), writeManifest(t, configmap("a"))
	cli.MustRun(t, "cast", both, "--release", "app")

	for name, tc := range map[string]struct {
		args []string
		want string // the refusal, if any
	}{
		"nothing wrong":            {[]string{both, "--release", "app"}, ""},
		"prunes, needs a yes":      {[]string{one, "--release", "app"}, ""},
		"prunes with --detach":     {[]string{one, "--release", "app", "--detach"}, "--detach is not allowed"},
		"owned by another release": {[]string{one, "--release", "other"}, "pass --adopt"},
	} {
		t.Run(name, func(t *testing.T) {
			dryRun := append([]string{"cast", "--dry-run"}, tc.args...)
			text := cli.Run(t, dryRun...)
			if text.Succeeded() != (tc.want == "") || !text.Contains(tc.want) {
				t.Errorf("want the refusal %q:\n%s", tc.want, text)
			}
			if tc.want != "" && text.Contains("Re-run without --dry-run") {
				t.Errorf("recommends a cast that would be refused:\n%s", text)
			}
			res := cli.Run(t, append(dryRun, "-o", "json")...)
			var out struct {
				Applyable bool
				Refused   string
			}
			if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
				t.Fatalf("not JSON: %v\n%s", err, res)
			}
			if ok := tc.want == ""; res.Succeeded() != ok || out.Applyable != ok || !strings.Contains(out.Refused, tc.want) {
				t.Errorf("want the refusal %q:\n%s", tc.want, res)
			}
			if tc.want != "" {
				if real := cli.Run(t, append([]string{"cast", "--yes"}, tc.args...)...); real.Succeeded() || !real.Contains(tc.want) {
					t.Errorf("the cast itself isn't refused:\n%s", real)
				}
			}
		})
	}
}

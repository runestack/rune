//go:build e2e
// +build e2e

package e2e

import (
	"regexp"
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
)

// A failed cast prunes nothing. What it had to prune must stay visible and go
// with the next cast, not keep running with no release that knows of it.
func TestRelease_AFailedCastKeepsItsPrunes(t *testing.T) {
	harness.RequireDocker(t)
	ctx := harness.New(t)
	const kept = "configmap:\n  name: kept\n  data:\n    - key: k\n      value: v\n"
	const old = "---\nconfigmap:\n  name: old\n  data:\n    - key: k\n      value: v\n"
	const broken = "---\nservice:\n  name: web\n  image: busybox:no-such-tag\n  scale: 1\n"
	waits := regexp.MustCompile(`(?s)Waiting to be pruned.*configmap\s+default/old`)

	ctx.CLI.MustRun(t, "cast", writeManifest(t, kept+old), "--yes", "--release", "app")
	if res := ctx.CLI.Run(t, "cast", writeManifest(t, kept+broken), "--yes", "--release", "app", "--timeout", "60s"); res.Succeeded() {
		t.Fatalf("the cast should have failed:\n%s", res)
	}
	ctx.CLI.MustRun(t, "get", "configmap", "old")
	if res := ctx.CLI.MustRun(t, "release", "status", "app"); !waits.MatchString(res.Stdout) {
		t.Fatalf("status doesn't say that old waits to be pruned:\n%s", res)
	}
	if res := ctx.CLI.MustRun(t, "release", "diff", "app"); !regexp.MustCompile(`prune\s+configmap/default/old`).MatchString(res.Stdout) {
		t.Fatalf("diff doesn't prune old:\n%s", res)
	}

	ctx.CLI.MustRun(t, "cast", writeManifest(t, kept), "--yes", "--release", "app")
	if res := ctx.CLI.Run(t, "get", "configmap", "old"); res.Succeeded() {
		t.Fatalf("the next cast didn't prune old:\n%s", res)
	}
	if res := ctx.CLI.MustRun(t, "release", "status", "app"); waits.MatchString(res.Stdout) {
		t.Fatalf("status still lists old:\n%s", res)
	}
}

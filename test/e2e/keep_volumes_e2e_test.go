//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/test/e2e/harness"
)

// `release delete --keep-volumes` keeps the data whatever the volume's policy, also
// from a cast that fails, until a deployed cast uses it or someone deletes it.
func TestReleaseDelete_KeepVolumes(t *testing.T) {
	harness.RequireDocker(t)
	root := t.TempDir()
	removeContainersOf(t, root)
	ctx := harness.New(t, harness.WithRunefileExtra(fmt.Sprintf(
		"[storage.drivers.local]\nlocalVolumeRoot = %q\nsnapshotRoot = %q\n", root, t.TempDir())))
	source := strings.Replace(claimTemplate, "retain", "delete", 1)
	good := strings.Replace(formattedDB("", source, "rm -rf /data/*; echo formatted > /data/format"), "name: db", "name: kept-db", 1)
	manifest, broken := writeManifest(t, good), writeManifest(t, strings.Replace(good, "command: sh", "command: nosuchprogram", 1))
	rows := filepath.Join(root, "default", "data-kept-db-0", "rows")
	has := func(want bool, when string) {
		t.Helper()
		ctx.Eventually(30*time.Second, fmt.Sprintf("data present = %v %s", want, when), func() bool {
			_, err := os.Stat(rows)
			return (err == nil) == want
		})
	}
	uninstall := func(flags ...string) string {
		t.Helper()
		out := ctx.CLI.MustRun(t, append([]string{"release", "delete", "kept", "--yes"}, flags...)...).Stdout
		ctx.Eventually(60*time.Second, "the service to be gone", func() bool {
			return !ctx.CLI.Run(t, "get", "service", "kept-db").Succeeded()
		})
		return out
	}
	wants := func(out, want string) {
		t.Helper()
		if !strings.Contains(out, want) {
			t.Fatalf("%q is missing in: %s", want, out)
		}
	}

	ctx.CLI.MustRun(t, "cast", manifest, "--yes", "--release", "kept")
	if err := os.WriteFile(rows, []byte("customer data"), 0o644); err != nil {
		t.Fatal(err)
	}
	wants(uninstall("--keep-volumes"), "default/data-kept-db-0 (1Gi, kept since ")
	has(true, "after a delete that keeps it")

	if got := ctx.CLI.Run(t, "cast", broken, "--yes", "--release", "kept", "--atomic", "--timeout", "15s"); got.Succeeded() {
		t.Fatalf("this cast must fail: %s", got.Stdout)
	}
	wants(uninstall(), "default/data-kept-db-0 (1Gi, kept since ")
	has(true, "after a failed cast and a delete without the flag")

	if got := ctx.CLI.Run(t, "cast", broken, "--yes", "--release", "kept", "--timeout", "15s"); got.Succeeded() {
		t.Fatalf("this cast must fail: %s", got.Stdout)
	}
	wants(ctx.CLI.MustRun(t, "scale", "kept-db", "2", "--detach").Stdout, "uses volume default/data-kept-db-0, which stays as it is: 1Gi, kept on purpose since ")
	uninstall()
	has(true, "after a cast that failed and was scaled")

	if got := ctx.CLI.Run(t, "volume", "delete", "data-kept-db-0"); got.Succeeded() {
		t.Fatalf("deleting a kept volume without a terminal needs --yes: %s", got.Stdout)
	}
	wants(ctx.CLI.MustRun(t, "cast", manifest, "--dry-run", "--release", "kept").Stdout, "uses kept volumes, with their data")
	wants(ctx.CLI.MustRun(t, "cast", manifest, "--yes", "--release", "kept").Stdout, "their reclaimPolicy applies again: default/data-kept-db-0 (1Gi, kept on purpose since ")
	has(true, "after the next cast")
	if out := uninstall(); strings.Contains(out, "kept since") {
		t.Fatalf("the deployed cast used it, so it is no longer kept: %s", out)
	}
	has(false, "after the next delete")
}

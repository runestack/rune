//go:build e2e
// +build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/test/e2e/harness"
)

// `retain` keeps a deleted service's data. Casting the service again finds that
// data, so an init step that formats a fresh volume must not run on it.
func TestRetainedVolume_IsNotInitializedAgain(t *testing.T) {
	for name, tc := range map[string]struct{ volume, source, extra string }{
		"own volume":       {"data-db-0", claimTemplate, ""},
		"operator's":       {"shared", "claim: { name: shared }", sharedVolume},
		"preserveOnDelete": {"data-db-0", strings.Replace(claimTemplate, "retain", "delete", 1), ""},
	} {
		t.Run(name, func(t *testing.T) {
			harness.RequireDocker(t)
			root := t.TempDir()
			removeContainersOf(t, root)
			ctx := harness.New(t, harness.WithRunefileExtra(fmt.Sprintf(
				"[storage]\npreserveOnDelete = %v\n[storage.drivers.local]\nlocalVolumeRoot = %q\nsnapshotRoot = %q\n",
				name == "preserveOnDelete", root, t.TempDir())))
			manifest := writeManifest(t, formattedDB(tc.extra, tc.source, "rm -rf /data/*; echo formatted > /data/format"))
			cast := func() string { return ctx.CLI.MustRun(t, "cast", manifest, "--yes", "--release", "db").Stdout }
			if out := cast(); strings.Contains(out, "didn't run") {
				t.Fatalf("a first cast has nothing to warn about: %s", out)
			}
			found, _ := filepath.Glob(filepath.Join(root, "*", tc.volume, "format"))
			if len(found) != 1 {
				t.Fatalf("the first cast didn't format the volume: %v", found)
			}
			rows := filepath.Join(filepath.Dir(found[0]), "rows")
			if err := os.WriteFile(rows, []byte("customer data"), 0o644); err != nil {
				t.Fatal(err)
			}

			ctx.CLI.MustRun(t, "delete", "service", "db", "--force")
			ctx.Eventually(60*time.Second, "the service to be gone", func() bool {
				return !ctx.CLI.Run(t, "get", "service", "db").Succeeded()
			})
			if _, err := os.Stat(rows); err != nil {
				t.Fatalf("the data wasn't kept: %v", err)
			}
			out := cast()
			if got, err := os.ReadFile(rows); err != nil || string(got) != "customer data" {
				t.Fatalf("casting the service again formatted its volume: %q, %v", got, err)
			}
			if !strings.Contains(out, `init step "format" didn't run on db-`) {
				t.Fatalf("cast doesn't say that it skipped the step: %s", out)
			}
		})
	}
}

// A rollback deletes a first cast's service and volume record, but not what its
// init step left on the volume. The corrected cast must finish the job.
func TestRetainedVolume_IsInitializedAfterAFailedFirstCast(t *testing.T) {
	for name, tc := range map[string]struct{ volume, source, extra string }{
		"own volume": {"data-db-0", claimTemplate, ""},
		"operator's": {"shared", "claim: { name: shared }", sharedVolume},
	} {
		t.Run(name, func(t *testing.T) {
			harness.RequireDocker(t)
			root := t.TempDir()
			removeContainersOf(t, root)
			ctx := harness.New(t, harness.WithRunefileExtra(fmt.Sprintf(
				"[storage.drivers.local]\nlocalVolumeRoot = %q\nsnapshotRoot = %q\n", root, t.TempDir())))
			cast := func(script string) harness.Result {
				return ctx.CLI.Run(t, "cast", writeManifest(t, formattedDB(tc.extra, tc.source, script)),
					"--yes", "--release", "db", "--atomic", "--timeout", "60s")
			}
			if got := cast("echo half > /data/half; exit 1"); got.Succeeded() {
				t.Fatalf("a cast whose init step fails must fail: %s", got.Stdout)
			}
			dir := filepath.Join(root, "default", tc.volume)
			if _, err := os.Stat(filepath.Join(dir, "half")); err != nil {
				t.Fatalf("the failed step's output should still be there: %v", err)
			}
			if got := cast("rm -rf /data/*; echo formatted > /data/format"); !got.Succeeded() {
				t.Fatalf("the corrected cast failed: %s %s", got.Stdout, got.Stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "format")); err != nil {
				t.Fatalf("the service runs on a volume that was never initialized: %v", err)
			}
		})
	}
}

// removeContainersOf removes the containers with a mount in root when the test
// ends. They outlive the server. Call it before the server is started, so that
// the server is gone by then and can't replace them.
func removeContainersOf(t *testing.T, root string) {
	t.Cleanup(func() {
		out, err := exec.Command("docker", "ps", "-a", "--filter", "label=rune.managed=true",
			"--format", `{{.Names}}`).Output()
		if err != nil {
			t.Errorf("list containers: %v", err)
		}
		for _, name := range strings.Fields(string(out)) {
			mounts, err := exec.Command("docker", "inspect", "--format", `{{range .Mounts}}{{println .Source}}{{end}}`, name).Output()
			if err != nil || !strings.Contains(string(mounts), root+"/") {
				continue // gone by now, or not ours
			}
			if out, err := exec.Command("docker", "rm", "-f", name).CombinedOutput(); err != nil {
				t.Errorf("remove container %s: %v: %s", name, err, out)
			}
		}
	})
}

const claimTemplate = `claimTemplate:
        storageClassName: local
        size: 1Gi
        accessMode: ReadWriteOnce
        reclaimPolicy: retain`

func formattedDB(extra, source, format string) string {
	return extra + fmt.Sprintf(`
service:
  name: db
  image: busybox:1.36
  scale: 1
  command: sh
  args: ["-c", "trap 'exit 0' TERM; while :; do sleep 0.2; done"]
  volumes:
    - name: data
      mountPath: /data
      %s
  initSteps:
    - name: format
      image: busybox:1.36
      command: sh
      args: ["-c", %q]
`, source, format)
}

const sharedVolume = `
volume:
  name: shared
  storageClassName: local
  size: 1Gi
  accessMode: ReadWriteOnce
`

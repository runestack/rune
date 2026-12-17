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

// `retain` keeps a deleted service's data. Casting the service again finds that
// data, so an init step that formats a fresh volume must not run on it.
func TestRetainedVolume_IsNotInitializedAgain(t *testing.T) {
	const claimTemplate = `claimTemplate:
        storageClassName: local
        size: 1Gi
        accessMode: ReadWriteOnce
        reclaimPolicy: retain`
	for name, tc := range map[string]struct{ volume, source, extra string }{
		"own volume":       {"data-db-0", claimTemplate, ""},
		"operator's":       {"shared", "claim: { name: shared }", sharedVolume},
		"preserveOnDelete": {"data-db-0", strings.Replace(claimTemplate, "retain", "delete", 1), ""},
	} {
		t.Run(name, func(t *testing.T) {
			harness.RequireDocker(t)
			root := t.TempDir()
			ctx := harness.New(t, harness.WithRunefileExtra(fmt.Sprintf(
				"[storage]\npreserveOnDelete = %v\n[storage.drivers.local]\nlocalVolumeRoot = %q\nsnapshotRoot = %q\n",
				name == "preserveOnDelete", root, t.TempDir())))
			manifest := writeManifest(t, tc.extra+fmt.Sprintf(`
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
      args: ["-c", "rm -rf /data/*; echo formatted > /data/format"]
`, tc.source))
			cast := func() { ctx.CLI.MustRun(t, "cast", manifest, "--yes", "--release", "db") }
			cast()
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
			cast()
			if got, err := os.ReadFile(rows); err != nil || string(got) != "customer data" {
				t.Fatalf("casting the service again formatted its volume: %q, %v", got, err)
			}
		})
	}
}

const sharedVolume = `
volume:
  name: shared
  storageClassName: local
  size: 1Gi
  accessMode: ReadWriteOnce
`

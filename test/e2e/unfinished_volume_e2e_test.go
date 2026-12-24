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

// runed is killed while a volume waits for its next attempt. The next run has
// to go on with it, although nothing changes the volume.
func TestUnfinishedVolume_IsTakenUpAfterARestart(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "data")
	ctx := harness.New(t, harness.WithRunefileExtra(fmt.Sprintf(
		"[storage.drivers.local-host]\nhostPathAllowlist = [%q]\nallowCreateMissing = false\n", root)))
	ctx.CLI.MustRun(t, "cast", writeManifest(t, fmt.Sprintf(`
volume:
  name: data
  storageClassName: local-host
  size: 1Gi
  accessMode: ReadWriteOnce
  reclaimPolicy: retain
  parameters:
    hostPath: %s
`, path)), "--yes", "--release", "data", "--detach")
	get := func() string { return ctx.CLI.Run(t, "volume", "get", "data").Stdout }
	ctx.Eventually(10*time.Second, "the first attempt to fail", func() bool {
		return strings.Contains(get(), "does not exist")
	})
	ctx.Server.KillAndRestart(t, func() {
		if err := os.Mkdir(path, 0o750); err != nil {
			t.Fatal(err)
		}
	})
	ctx.Eventually(10*time.Second, "the volume to be available", func() bool {
		return strings.Contains(get(), "Available")
	})
}

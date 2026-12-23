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
	"github.com/stretchr/testify/require"
)

// A snapshot has the files of one moment, also after a failed one of its name.
func TestSnapshot_AfterAFailedOne(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	volumes, snapshots := t.TempDir(), t.TempDir()
	ctx := harness.New(t, harness.WithRunefileExtra(fmt.Sprintf(
		"[storage.drivers.local]\nlocalVolumeRoot = %q\nsnapshotRoot = %q\n", volumes, snapshots)))
	ctx.CLI.MustRun(t, "cast", writeManifest(t, `
volume:
  name: data
  storageClassName: local
  size: 1Gi
  accessMode: ReadWriteOnce
  reclaimPolicy: retain
`), "--yes", "--release", "data", "--detach")
	has := func(what, name, status string) {
		t.Helper()
		ctx.Eventually(10*time.Second, what+" "+name+" to be "+status, func() bool {
			return strings.Contains(ctx.CLI.Run(t, what, "get", name).String(), status)
		})
	}
	has("volume", "data", "Available")

	volume, snapshot := filepath.Join(volumes, "default", "data"), filepath.Join(snapshots, "default", "nightly")
	require.NoError(t, os.WriteFile(filepath.Join(volume, "a-old"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(volume, "b-locked"), []byte("x"), 0))
	ctx.CLI.MustRun(t, "snapshot", "create", "data", "--name", "nightly")
	has("snapshot", "nightly", "Failed")
	require.NoDirExists(t, snapshot)

	// Another one, whose record got lost, stays until there is a new one.
	require.NoError(t, os.MkdirAll(snapshot, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(snapshot, "a-old"), []byte("x"), 0o600))
	ctx.CLI.MustRun(t, "snapshot", "delete", "nightly")
	has("snapshot", "nightly", "not found")
	require.FileExists(t, filepath.Join(snapshot, "a-old"))

	require.NoError(t, os.Remove(filepath.Join(volume, "a-old")))
	require.NoError(t, os.Remove(filepath.Join(volume, "b-locked")))
	require.NoError(t, os.WriteFile(filepath.Join(volume, "new"), []byte("x"), 0o600))
	ctx.CLI.MustRun(t, "snapshot", "create", "data", "--name", "nightly")
	has("snapshot", "nightly", "Ready")
	files, err := os.ReadDir(snapshot)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "new", files[0].Name())

	ctx.CLI.MustRun(t, "snapshot", "restore", "nightly", "--as", "restored")
	has("volume", "restored", "Available")
	require.FileExists(t, filepath.Join(volumes, "default", "restored", "new"))

	require.Contains(t, ctx.CLI.MustRun(t, "snapshot", "delete", "nightly", "--abandon-storage").String(), snapshot)
	has("snapshot", "nightly", "not found")
	require.FileExists(t, filepath.Join(snapshot, "new"))
}

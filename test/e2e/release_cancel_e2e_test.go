//go:build e2e
// +build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/runestack/rune/test/e2e/harness"
	"github.com/stretchr/testify/require"
)

// A cast whose service never gets ready can be stopped from another terminal,
// and the release is free again.
func TestReleaseCancel(t *testing.T) {
	c := harness.New(t)
	manifest := writeManifest(t, `
service:
  name: never
  image: busybox:1.36
  command: sh
  args: ["-c", "sleep 3600"]
  scale: 1
  health:
    readiness:
      type: tcp
      port: 9999
      intervalSeconds: 5
`)
	inProgress := func() {
		c.Eventually(30*time.Second, "the cast to be in progress", func() bool {
			return c.CLI.Run(t, "release", "status", "app").Contains("pending")
		})
	}

	c.CLI.MustRun(t, "cast", manifest, "--release", "app", "--detach")
	busy := c.CLI.Run(t, "release", "delete", "app", "--yes")
	require.False(t, busy.Succeeded(), busy.String())
	require.True(t, busy.Contains("rune release cancel app -n default --revision 1"), busy.String())
	out := c.CLI.MustRun(t, "release", "cancel", "app", "--revision", "1")
	require.True(t, out.Contains("Cancelled revision 1 of default/app"), out.String())

	waiting := make(chan harness.Result, 1)
	go func() { waiting <- c.CLI.Run(t, "cast", manifest, "--release", "app", "--yes", "--atomic") }()
	inProgress()
	out = c.CLI.MustRun(t, "release", "cancel", "app")
	require.True(t, out.Contains("rolled back"), out.String())
	res := <-waiting
	require.False(t, res.Succeeded(), res.String())
	require.True(t, res.Contains("cancelled by `rune release cancel`"), res.String())

	again := c.CLI.Run(t, "release", "cancel", "app")
	require.False(t, again.Succeeded(), again.String())
	require.True(t, again.Contains("no cast of default/app is in progress"), again.String())
	c.CLI.MustRun(t, "release", "delete", "app", "--yes")
}

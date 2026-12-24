//go:build e2e
// +build e2e

package e2e

import (
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/upgrade"
	"github.com/runestack/rune/test/e2e/harness"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// upgradeTarget is a published release, so the CLI test resolves real
// checksums. Which release does not matter: staging is refused before any
// download.
const upgradeTarget = "v0.0.1-dev.147"

// TestUpgradeServer_RefusedWithoutUnits covers the refusals a harness runed can
// reach. On linux they depend on the host: under systemd the units are missing,
// and in most containers there is no systemd. Off linux the stager is not wired
// at all. upgrade-in-progress needs the units installed.
func TestUpgradeServer_RefusedWithoutUnits(t *testing.T) {
	if _, err := os.Stat("/etc/systemd/system/" + upgrade.UpgradePathUnit); err == nil {
		t.Skip("this host has the applier units installed; units-missing is unreachable")
	}
	ctx := harness.New(t)
	c, cancel := ctx.Ctx()
	defer cancel()

	_, err := generated.NewAdminServiceClient(ctx.Conn()).UpgradeServer(c, &generated.UpgradeServerRequest{
		Version: upgradeTarget,
		Sha256:  strings.Repeat("0", 64),
	})
	st, _ := status.FromError(err)
	if runtime.GOOS != "linux" {
		if st.Code() != codes.Unimplemented {
			t.Fatalf("off linux UpgradeServer should be Unimplemented, got %v", err)
		}
		return
	}
	if st.Code() != codes.FailedPrecondition {
		t.Fatalf("want FailedPrecondition, got %v", err)
	}
	reason, explained := upgrade.ReasonUnitsMissing, []string{"upgrade helper isn't set up", "upgrade-server.sh"}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		reason, explained = upgrade.ReasonNoSystemd, []string{"isn't running under systemd"}
	}
	if r := upgrade.PreconditionReason(st.Message()); r != reason {
		t.Fatalf("want reason %q, got %q (%s)", reason, r, st.Message())
	}
	if _, err := os.Stat(upgrade.StagingDir(ctx.Server.DataDir)); err == nil {
		t.Fatal("a refused upgrade left a staging dir behind")
	}

	// --server keeps the CLI from replacing its own binary.
	res := ctx.CLI.Run(t, "upgrade", upgradeTarget, "--server", "-y")
	if res.Succeeded() {
		t.Fatalf("--server upgrade against a host that can't do it should fail:\n%s", res)
	}
	if res.Contains("fetching checksums.txt") {
		t.Skipf("could not reach the release on GitHub:\n%s", res)
	}
	for _, want := range explained {
		if !res.Contains(want) {
			t.Fatalf("want %q in the explanation, got:\n%s", want, res)
		}
	}
}

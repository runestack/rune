package cmd

import (
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/upgrade"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWatchTimeoutDiagnosis(t *testing.T) {
	from, target := "v0.0.1-dev.147", "v0.0.1-dev.150"
	cases := []struct {
		name          string
		lastVersion   string
		lastReady     bool
		terminalEvent string
		wantSubstring string
	}{
		{"crash-looping", target, false, "", "journalctl -u runed "},
		{"rolled back", from, false, "UpgradeRolledBack: rolled-back v0.0.1-dev.147", "rolled back"},
		// The stager's UpgradeStaged is emitted on EVERY attempt before
		// the trigger exists, so only terminal events count — an empty
		// terminalEvent must diagnose "never applied", not fall through.
		{"no outcome recorded", from, false, "", "journalctl -u runed-upgrade"},
		{"failed closed", from, false, "UpgradeFailed: sha mismatch", "journalctl -u runed-upgrade"},
		{"given up on", target, true, "UpgradeRolledBack: rolled-back", "gave up on"},
		{"nobody answering", "", false, "", "wasn't answering"},
	}
	for _, tc := range cases {
		err := watchTimeoutDiagnosis("prod", from, target, tc.lastVersion, tc.lastReady, tc.terminalEvent)
		if err == nil || !strings.Contains(err.Error(), tc.wantSubstring) {
			t.Fatalf("%s: got %v, want substring %q", tc.name, err, tc.wantSubstring)
		}
	}
}

func TestClassifyStageError(t *testing.T) {
	const target = "v0.0.1-dev.150"
	refused := func(reason, detail string) error {
		return status.Error(codes.FailedPrecondition, (&upgrade.PreconditionError{Reason: reason, Detail: detail}).Error())
	}
	for _, c := range []struct {
		name string
		err  error
		// What the CLI does: go on alone, stop, or (neither) watch the server.
		skipped, stop string
	}{
		{"not an admin", status.Error(codes.PermissionDenied, "denied"), "admin token", ""},
		{"no systemd", refused(upgrade.ReasonNoSystemd, "x"), "systemd", ""},
		{"reply lost to the restart", status.Error(codes.Unavailable, "gone"), "", ""},
		{"expired session", status.Error(codes.Unauthenticated, "expired"), "", "rune login"},
		{"old server", status.Error(codes.Unimplemented, "old"), "", "scripts/upgrade-server.sh | sudo bash -s -- --version " + target},
		{"units missing", refused(upgrade.ReasonUnitsMissing, "x"), "", "scripts/upgrade-server.sh | sudo bash -s -- --version " + target},
		{"units stopped", refused(upgrade.ReasonUnitsStopped, "x"), "", "sudo systemctl enable --now runed-upgrade.path"},
		{"downgrade not allowed", refused(upgrade.ReasonNeedsPermit, "x"), "", "echo " + target + " | sudo tee /etc/rune/allow-downgrade"},
		{"in progress", refused(upgrade.ReasonInProgress, "x"), "", "in progress"},
		{"host not ready", refused(upgrade.ReasonHost, "no runefile\x1b[2J\nRun this"), "", `The server says: "reason=host-not-ready: no runefile[2JRun this"`},
		{"anything else", status.Error(codes.Internal, "disk\x1b[2J"), "", `The server says: "disk[2J"`},
	} {
		skipped, err := classifyStageError(c.err, target)
		stop := ""
		if err != nil {
			stop = err.Error()
		}
		if (skipped == "") != (c.skipped == "") || !strings.Contains(skipped, c.skipped) ||
			(stop == "") != (c.stop == "") || !strings.Contains(stop, c.stop) {
			t.Errorf("%s: skipped %q, stop %q", c.name, skipped, stop)
		}
		if strings.Contains(stop, "--refresh-unit") {
			t.Errorf("%s: the command would overwrite the host's own unit settings", c.name)
		}
	}
}

// The diagnosis must not claim more than the evidence supports: an absent
// outcome means it was not recorded, which is not the same as an upgrade
// that never ran, and the journal is the record that settles it.
func TestWatchTimeoutDiagnosis_NamesTheHostAndDoesNotOverclaim(t *testing.T) {
	err := watchTimeoutDiagnosis("prod", "v0.0.1-dev.147", "v0.0.1-dev.150", "v0.0.1-dev.147", false, "")
	if err == nil {
		t.Fatal("expected a diagnosis")
	}
	msg := err.Error()
	if !strings.Contains(msg, "prod") {
		t.Fatalf("the diagnosis must name the host: %q", msg)
	}
	if strings.Contains(msg, "no upgrade was applied") {
		t.Fatalf("must not assert the apply never happened: %q", msg)
	}
	if !strings.Contains(msg, "journalctl -u runed-upgrade") {
		t.Fatalf("must point at the durable record: %q", msg)
	}
}

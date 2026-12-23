package cmd

import (
	"strings"
	"testing"
)

// `admin service create -n ""` would grant cluster-wide without a word — the
// opposite of what the flag is for. An explicitly empty --namespace is refused
// before any server dial; omitting the flag stays the deliberate cluster-wide path.
func TestServiceCreate_RefusesExplicitEmptyNamespace(t *testing.T) {
	cmd := newAdminServiceCreateCmd()
	cmd.SetArgs([]string{"svc", "--namespace", ""})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--namespace was given empty") {
		t.Fatalf("want an empty --namespace refusal before dialing, got: %v", err)
	}
}

// A whitespace-only --namespace is the same mistake as an empty one (an unset
// shell variable, say); it is trimmed and refused, not sent as a space.
func TestServiceCreate_RefusesWhitespaceNamespace(t *testing.T) {
	cmd := newAdminServiceCreateCmd()
	cmd.SetArgs([]string{"svc", "--namespace", "   "})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--namespace was given empty") {
		t.Fatalf("want a whitespace --namespace refused, got: %v", err)
	}
}

// Omitting --namespace is the deliberate cluster-wide path: it must get past the
// guard (failing later only for want of a server), never the empty-value refusal.
func TestServiceCreate_OmittedNamespaceNotRefused(t *testing.T) {
	cmd := newAdminServiceCreateCmd()
	cmd.SetArgs([]string{"svc"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err != nil && strings.Contains(err.Error(), "--namespace was given empty") {
		t.Fatalf("omitting --namespace should not hit the empty refusal, got: %v", err)
	}
}

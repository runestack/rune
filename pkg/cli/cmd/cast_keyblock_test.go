package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// keyBlockedNote is the plan note the server attaches to a secret prune it would
// refuse while the master key is unusable, built on the shared marker so these
// tests track the real recognition.
func keyBlockedNote() string {
	return "would be refused: " + types.SecretKeyUnusableNote + " (no key); the cast won't delete this until the key is restored"
}

// The client-side refusal fires on a blocked secret prune and names the secret
// with its namespace (two "creds" in different namespaces must not look alike).
func TestRefuseKeyBlockedSecretPrune(t *testing.T) {
	blocked := ch("prune", "secret", "creds")
	blocked.Notes = []string{keyBlockedNote()}
	err := refuseKeyBlockedSecretPrune(planWith(blocked))
	require.Error(t, err, "a blocked secret prune must be refused")
	require.Contains(t, err.Error(), "default/creds", "the secret is named with its namespace")

	// No such note: nothing to refuse.
	require.NoError(t, refuseKeyBlockedSecretPrune(planWith(ch("prune", "secret", "other"))))
	// The note on a non-secret prune is not this refusal's business.
	cfg := ch("prune", "configmap", "c")
	cfg.Notes = []string{keyBlockedNote()}
	require.NoError(t, refuseKeyBlockedSecretPrune(planWith(cfg)))
}

// The plan block (dry run / confirm screen / rollback preview) shows the note,
// naming the secret with its namespace — not only the JSON output.
func TestRenderPlanBlockShowsKeyBlockedNote(t *testing.T) {
	c := ch("prune", "secret", "creds")
	c.Notes = []string{keyBlockedNote()}
	var out bytes.Buffer
	renderPlanBlock(&out, "app", "default", 0, planWith(c))
	require.Contains(t, out.String(), types.SecretKeyUnusableNote, "the note must appear in the plan block")
	require.Contains(t, out.String(), "secret default/creds", "the note names the namespace-qualified secret")
}

// A rollback whose plan would prune a key-blocked secret is refused before it
// applies.
func TestApproveRollbackRefusesKeyBlockedSecretPrune(t *testing.T) {
	blocked := ch("prune", "secret", "creds")
	blocked.Notes = []string{keyBlockedNote()}
	var out bytes.Buffer
	err := approveRollback(&out, "app", "default", planWith(blocked), nil, &castOptions{}, true)
	require.ErrorContains(t, err, "default/creds")
}

// get's secret list note prints the server's explanation verbatim, not a forced
// "locked" wording, and nothing when there's nothing to explain.
func TestPrintSecretListNote(t *testing.T) {
	var out bytes.Buffer
	printSecretListNote(&out, "2 secret(s) can't be decrypted with the current master key")
	require.Equal(t, "note: 2 secret(s) can't be decrypted with the current master key\n", out.String())
	require.NotContains(t, out.String(), "locked and not shown")

	out.Reset()
	printSecretListNote(&out, "")
	require.Empty(t, out.String())
}

// A refused dry run exits non-zero even as `-o json` (RUNE #630), and the JSON
// reports it refused and not applyable, naming the namespaced secret. Catches
// both dropping the client-side refusal and a JSON path that returns nil.
func TestCastDryRunJSONRefusesBlockedSecretPrune(t *testing.T) {
	s, addr := startPlanServer(t)
	s.plan = &generated.Plan{
		Release: "app", Namespace: "default", Applyable: true, Revision: 3,
		CreatedAt: "2026-12-17T04:00:00Z",
		Changes: []*generated.PlannedChange{{
			Ref:    &generated.OwnerRef{ResourceType: "secret", Namespace: "default", Name: "creds"},
			Action: generated.Action_ACTION_PRUNE,
			Notes:  []string{keyBlockedNote()},
		}},
	}
	writeCLIConfig(t, "contexts: {}\n")
	old := viper.GetString("contexts.default.server")
	viper.Set("contexts.default.server", addr)
	t.Cleanup(func() { viper.Set("contexts.default.server", old) })
	file := filepath.Join(t.TempDir(), "app.yaml")
	writeFile(t, file, "configmap: {name: cfg, data: {k: v}}\n")

	var err error
	out := captureStdout(t, func() {
		err = runCast(context.Background(), []string{file},
			optsNS("default", &castOptions{timeoutStr: "10s", dryRun: true, output: "json"}))
	})
	require.Error(t, err, "a refused --dry-run -o json must exit non-zero")

	var jo castJSONOutput
	require.NoError(t, json.Unmarshal([]byte(out), &jo), out)
	require.False(t, jo.Applyable, "a refused plan is not applyable")
	require.Contains(t, jo.Refused, "default/creds", "the refusal names the namespaced secret")
}

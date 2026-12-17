package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
)

func TestPolicyRuleScope(t *testing.T) {
	for _, tc := range []struct {
		ns, want string
	}{
		{"", "all namespaces"},
		{"*", "all namespaces"},
		{"staging", `namespace "staging"`},
	} {
		if got := policyRuleScope(tc.ns); got != tc.want {
			t.Errorf("policyRuleScope(%q) = %q, want %q", tc.ns, got, tc.want)
		}
	}
}

func TestPrintPolicy_SpellsOutEveryRuleScope(t *testing.T) {
	p := &generated.Policy{
		Name:        "ops",
		Description: "operators",
		Rules: []*generated.PolicyRule{
			{Resource: "services", Verbs: []string{"get", "list"}, Namespace: "staging"},
			{Resource: "secrets", Verbs: []string{"get"}}, // empty namespace == everywhere
		},
	}
	var buf bytes.Buffer
	printPolicy(&buf, p)
	out := buf.String()

	for _, want := range []string{
		"Policy: ops",
		"operators",
		`services [get, list] in namespace "staging"`,
		"secrets [get] in all namespaces",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n---\n%s", want, out)
		}
	}
}

func TestPrintPolicy_NoRules(t *testing.T) {
	var buf bytes.Buffer
	printPolicy(&buf, &generated.Policy{Name: "empty", Builtin: true})
	out := buf.String()
	if !strings.Contains(out, "Policy: empty (built-in)") || !strings.Contains(out, "Rules: (none)") {
		t.Errorf("unexpected output for an empty built-in policy:\n%s", out)
	}
}

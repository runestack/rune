package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
)

// A policy rule whose namespace key is misspelled is refused, not accepted with
// an empty namespace — which the authorizer would read as every namespace,
// widening the grant cluster-wide instead of pinning it to the one intended.
func TestParsePolicyDocument_RefusesMisspelledNamespace(t *testing.T) {
	doc := `{"name":"team-ro","rules":[{"resource":"secrets","verbs":["get"],"namepsace":"team"}]}`
	if _, err := parsePolicyDocument([]byte(doc)); err == nil {
		t.Fatal("expected a misspelled `namespace` key to be refused")
	}
}

// An unknown field anywhere in the document is likewise refused.
func TestParsePolicyDocument_RefusesUnknownField(t *testing.T) {
	doc := `{"name":"x","scope":"cluster","rules":[]}`
	if _, err := parsePolicyDocument([]byte(doc)); err == nil {
		t.Fatal("expected an unknown top-level field to be refused")
	}
}

// A well-formed rule parses, and a deliberately omitted namespace (a
// cluster-scoped grant) is preserved as empty — the strict parse must not break
// the legitimate unpinned rule.
func TestParsePolicyDocument_AcceptsValidRules(t *testing.T) {
	doc := `{"name":"mixed","rules":[` +
		`{"resource":"secrets","verbs":["get"],"namespace":"team"},` +
		`{"resource":"namespaces","verbs":["get"]}` +
		`]}`
	p, err := parsePolicyDocument([]byte(doc))
	if err != nil {
		t.Fatalf("valid policy rejected: %v", err)
	}
	if len(p.GetRules()) != 2 {
		t.Fatalf("got %d rules, want 2", len(p.GetRules()))
	}
	if ns := p.GetRules()[0].GetNamespace(); ns != "team" {
		t.Errorf("rule 0 namespace = %q, want \"team\"", ns)
	}
	if ns := p.GetRules()[1].GetNamespace(); ns != "" {
		t.Errorf("rule 1 (cluster-scoped) namespace = %q, want empty", ns)
	}
}

// Content after the first JSON object is refused: a lenient decoder stored only
// the first document and silently dropped the rest, so a second policy — or a
// pinning rule split into a trailing object — would vanish without a word.
func TestParsePolicyDocument_RefusesTrailingContent(t *testing.T) {
	for _, doc := range []string{
		`{"name":"a","rules":[]}{"name":"b","rules":[]}`,   // two documents
		`{"name":"a","rules":[]}` + "\n" + `trailing junk`, // stray text
	} {
		if _, err := parsePolicyDocument([]byte(doc)); err == nil {
			t.Errorf("expected trailing content to be refused: %q", doc)
		}
	}
	// A single object with trailing whitespace/newline is still fine.
	if _, err := parsePolicyDocument([]byte(`{"name":"a","rules":[]}` + "\n\n")); err != nil {
		t.Errorf("a single document with trailing newline should parse: %v", err)
	}
}

// The unknown-field error names the fields a policy file may contain, so an admin
// who added comment/$schema/apiVersion sees what to remove.
func TestParsePolicyDocument_UnknownFieldErrorListsAllowedFields(t *testing.T) {
	_, err := parsePolicyDocument([]byte(`{"name":"x","$schema":"...","rules":[]}`))
	if err == nil || !strings.Contains(err.Error(), "name, description, and rules") {
		t.Fatalf("expected the error to list allowed fields, got: %v", err)
	}
}

// A rule that sets its namespace to "" or null — including the widening
// `"namespace":"team","namespace":""` a lenient decoder collapsed to "" — is
// refused, while "*" and an omitted namespace (both legitimately all/cluster)
// still parse.
func TestParsePolicyDocument_NamespaceEmptinessRules(t *testing.T) {
	rule := func(ns string) string {
		return `{"name":"p","rules":[{"resource":"secrets","verbs":["get"]` + ns + `}]}`
	}
	refused := map[string]string{
		"explicit empty":     rule(`,"namespace":""`),
		"explicit null":      rule(`,"namespace":null`),
		"duplicate widening": rule(`,"namespace":"team","namespace":""`),
	}
	for name, doc := range refused {
		if _, err := parsePolicyDocument([]byte(doc)); err == nil {
			t.Errorf("%s: expected a refusal", name)
		}
	}
	ok := map[string]string{
		"star":    rule(`,"namespace":"*"`),
		"omitted": rule(``),
		"named":   rule(`,"namespace":"team"`),
	}
	for name, doc := range ok {
		if _, err := parsePolicyDocument([]byte(doc)); err != nil {
			t.Errorf("%s: should parse, got: %v", name, err)
		}
	}
}

// A UTF-8 byte-order mark on the file is stripped, so a BOM-prefixed document
// parses as the same policy rather than failing on a mangled first key.
func TestParsePolicyDocument_StripsBOM(t *testing.T) {
	doc := "\xef\xbb\xbf" + `{"name":"p","rules":[{"resource":"secrets","verbs":["get"],"namespace":"team"}]}`
	p, err := parsePolicyDocument([]byte(doc))
	if err != nil {
		t.Fatalf("BOM-prefixed document should parse: %v", err)
	}
	if p.GetName() != "p" {
		t.Fatalf("name = %q, want \"p\"", p.GetName())
	}
}

// The refusal reaches the user through the `create` command, not only the helper:
// the parse runs before any server dial, so a bad file fails without a server.
func TestPolicyCreateCommand_RefusesBadFileBeforeDial(t *testing.T) {
	dir := t.TempDir()
	for name, doc := range map[string]string{
		"two-docs.json": `{"name":"a","rules":[]}{"name":"b","rules":[]}`,
		"typo.json":     `{"name":"a","rules":[{"resource":"secrets","verbs":["get"],"namepsace":"team"}]}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := newAdminPolicyCreateCmd()
		cmd.SetArgs([]string{"--file", path})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "parse policy file") {
			t.Fatalf("%s: want a parse refusal before dialing, got: %v", name, err)
		}
	}
}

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

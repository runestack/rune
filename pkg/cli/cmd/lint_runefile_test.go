package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func lintBody(t *testing.T, name, body string) []string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f, _ := lintFile(p, []byte(body))
	var out []string
	for _, e := range f.Errors {
		out = append(out, e.Message)
		if e.LineNumber == 0 && strings.Contains(e.Message, "yaml: line") {
			t.Errorf("syntax error reported without its line: %s", e.Message)
		}
	}
	return out
}

func TestLintFile_RunefileNestedUnknownKey(t *testing.T) {
	got := lintBody(t, "runefile.yaml", "server:\n  grpc_address: \":7863\"\nlog:\n  verbosity: debug\n")
	if len(got) != 1 || !strings.Contains(got[0], "unknown key 'log.verbosity'") {
		t.Fatalf("want one unknown-key error for log.verbosity, got %q", got)
	}
}

func TestLintFile_DockerOnlyRunefileIsDetected(t *testing.T) {
	if got := lintBody(t, "registries.yaml", "docker:\n  registries: []\n"); len(got) != 0 {
		t.Fatalf("want a clean runefile, got %q", got)
	}
}

// A file that doesn't parse reports the parser's error and line, which
// --fix needs, not "unrecognized resource type".
func TestLintFile_SyntaxErrorKeepsItsLine(t *testing.T) {
	got := lintBody(t, "web.yaml", "service:\n  name: web\n  image nginx\n    port: 80\n")
	if len(got) != 1 || !strings.Contains(got[0], "failed to inspect file") {
		t.Fatalf("want the parse error, got %q", got)
	}
}

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
)

// TLS settings must take effect for the current context whatever it is
// named — not only a context literally called "default". Regression for the
// bug where loadCurrentContextIntoViper copied only server/token/namespace.
func TestTLSAppliesForNonDefaultContext(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	t.Setenv("RUNE_CLI_CONFIG", cfgPath)
	if err := os.WriteFile(cfgPath, []byte(`current-context: prod
contexts:
  prod:
    server: 10.0.0.9:7863
    token: t
    tls: true
    caFingerprint: "sha256:abcd"
  default:
    server: 127.0.0.1:7863
    insecurePlaintext: true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	viper.Reset()
	t.Cleanup(viper.Reset)
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatalf("load current context: %v", err)
	}

	opts := buildClientOptions("")
	if !opts.UseTLS {
		t.Fatal("UseTLS false for a prod context with tls:true (TLS ignored outside \"default\")")
	}
	if opts.TLSPinSHA256 != "sha256:abcd" {
		t.Fatalf("pin = %q, want the prod context's", opts.TLSPinSHA256)
	}
	// The unrelated "default" context's insecurePlaintext must not leak in.
	if viper.GetBool("contexts.default.insecurePlaintext") {
		t.Fatal("a different context's insecurePlaintext leaked onto the current one")
	}
}

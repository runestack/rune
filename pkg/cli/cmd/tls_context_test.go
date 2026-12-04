package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
)

func writeCLIConfig(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	t.Setenv("RUNE_CLI_CONFIG", cfgPath)
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TLS settings take effect for the current context whatever it is named, and
// every TLS field is copied — not only tls and the pin. Dropping any copy
// line in loadCurrentContextIntoViper fails this.
func TestTLSAppliesForNonDefaultContext(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: 10.0.0.9:7863
    token: t
    tls: true
    caFingerprint: "sha256:abcd"
    caFile: /etc/rune/ca.pem
    insecurePlaintext: false
  default:
    server: 127.0.0.1:7863
    insecurePlaintext: true
`)
	viper.Reset()
	t.Cleanup(viper.Reset)
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatalf("load current context: %v", err)
	}
	opts := buildClientOptions("")
	if !opts.UseTLS {
		t.Error("UseTLS false for a prod context with tls:true")
	}
	if opts.TLSPinSHA256 != "sha256:abcd" {
		t.Errorf("pin = %q, want prod's", opts.TLSPinSHA256)
	}
	if opts.TLSCertFile != "/etc/rune/ca.pem" {
		t.Errorf("caFile = %q, want prod's", opts.TLSCertFile)
	}
	// The "default" context's insecurePlaintext must not bleed onto prod.
	if viper.GetBool("contexts.default.insecurePlaintext") {
		t.Error("default context's insecurePlaintext leaked onto the current context")
	}
}

// A current context with no token must not inherit the file's "default"
// context token (which viper.ReadInConfig loads into the same slot).
func TestCurrentContextClearsStaleDefaultToken(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: 10.0.0.9:7863
`)
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("contexts.default.token", "stale-default-token") // as ReadInConfig would
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}
	if got := viper.GetString("contexts.default.token"); got != "" {
		t.Fatalf("stale default token survived: %q", got)
	}
}

// An --api-server override honours a grpcs:// scheme and never reuses the
// context's pin for a different server.
func TestOverrideSchemeAndPinScope(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: prodhost:7863
    token: t
    tls: true
    caFingerprint: "sha256:abcd"
`)
	viper.Reset()
	t.Cleanup(viper.Reset)
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}

	// Different host, grpcs:// → TLS on, but prod's pin must not be reused.
	o := buildClientOptions("grpcs://otherhost:7863")
	if !o.UseTLS {
		t.Error("grpcs:// override did not enable TLS")
	}
	if o.TLSPinSHA256 != "" {
		t.Errorf("prod's pin reused for a different server: %q", o.TLSPinSHA256)
	}

	// Different host, no scheme → plaintext, no pin.
	o = buildClientOptions("otherhost:7863")
	if o.UseTLS || o.TLSPinSHA256 != "" {
		t.Errorf("override to another host should be plain + unpinned: tls=%v pin=%q", o.UseTLS, o.TLSPinSHA256)
	}

	// Same host as the context → the context's tls + pin apply.
	o = buildClientOptions("grpcs://prodhost:7863")
	if !o.UseTLS || o.TLSPinSHA256 != "sha256:abcd" {
		t.Errorf("same-server override lost tls/pin: tls=%v pin=%q", o.UseTLS, o.TLSPinSHA256)
	}
}

func TestIsLoopbackAddress(t *testing.T) {
	for _, a := range []string{"127.0.0.1:7863", "localhost:7863", "[::1]:7863", "[::1]"} {
		if !isLoopbackAddress(a) {
			t.Errorf("%q should be loopback", a)
		}
	}
	for _, a := range []string{"10.0.0.1:7863", "example.com:7863"} {
		if isLoopbackAddress(a) {
			t.Errorf("%q should not be loopback", a)
		}
	}
}

// Re-running `context set` on a context must keep its TLS fields, not reset
// them to a bare Context{}.
func TestContextSetPreservesTLSFields(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: prodhost:7863
    token: old
    tls: true
    caFingerprint: "sha256:abcd"
    caFile: /etc/rune/ca.pem
    insecurePlaintext: true
`)
	cmd := newContextSetCmd()
	cmd.SetArgs([]string{"prod", "--server", "prodhost:7863", "--token", "new"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context set: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Token != "new" {
		t.Errorf("token not updated: %q", ctx.Token)
	}
	if !ctx.TLS || ctx.CAFingerprint != "sha256:abcd" || ctx.CAFile != "/etc/rune/ca.pem" || !ctx.InsecurePlaintext {
		t.Fatalf("context set erased TLS fields: %+v", ctx)
	}
}

// Logging in again (e.g. after a token expires) must keep the context's TLS
// settings rather than dropping to plaintext.
func TestLoginPreservesTLSFields(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: prodhost:7863
    token: old
    tls: true
    caFingerprint: "sha256:abcd"
`)
	cmd := newLoginCmd()
	cmd.SetArgs([]string{"prod", "--server", "prodhost:7863", "--token", "new", "--no-verify"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("login: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Token != "new" {
		t.Errorf("token not updated: %q", ctx.Token)
	}
	if !ctx.TLS || ctx.CAFingerprint != "sha256:abcd" {
		t.Fatalf("login erased TLS fields: %+v", ctx)
	}
}

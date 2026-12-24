package cmd

import (
	"bytes"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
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
	// Seed the slot with a different context's values, as viper.ReadInConfig
	// does from the file's "default" context, so a dropped copy line in
	// loadCurrentContextIntoViper is caught (the stale value would survive).
	viper.Set("contexts.default.tls", false)
	viper.Set("contexts.default.caFingerprint", "sha256:stale")
	viper.Set("contexts.default.caFile", "/stale")
	viper.Set("contexts.default.insecurePlaintext", true)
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

	// Different host, no scheme → TLS stays on (a pinned context asks for TLS),
	// but prod's pin must not travel to it.
	o = buildClientOptions("otherhost:7863")
	if !o.UseTLS || o.TLSPinSHA256 != "" {
		t.Errorf("override to another host should be TLS + unpinned: tls=%v pin=%q", o.UseTLS, o.TLSPinSHA256)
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

// Changing the server on an existing context must clear the pinned
// certificate — it was bound to the old host, so carrying it over would
// either pin the wrong server or refuse the new one. The server itself must
// still update.
func TestLoginClearsPinOnServerChange(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: oldhost:7863
    token: old
    tls: true
    caFingerprint: "sha256:abcd"
    caFile: /etc/rune/ca.pem
`)
	cmd := newLoginCmd()
	cmd.SetArgs([]string{"prod", "--server", "newhost:7863", "--token", "new", "--no-verify"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("login: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Server != "newhost:7863" {
		t.Errorf("server not updated: %q", ctx.Server)
	}
	if ctx.CAFingerprint != "" || ctx.CAFile != "" {
		t.Fatalf("stale pin survived a server change: fp=%q caFile=%q", ctx.CAFingerprint, ctx.CAFile)
	}
}

// Logging in without --server must keep the context's existing server (and so
// its pin), not force localhost. A localhost flag default would wipe the pin
// and rewrite the server on every pinned context — and pass every other test.
func TestLoginNoServerFlagKeepsServerAndPin(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: prodhost:7863
    token: old
    tls: true
    caFingerprint: "sha256:abcd"
    caFile: /etc/rune/ca.pem
`)
	cmd := newLoginCmd()
	cmd.SetArgs([]string{"prod", "--token", "new", "--no-verify"}) // no --server
	if err := cmd.Execute(); err != nil {
		t.Fatalf("login: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Server != "prodhost:7863" {
		t.Errorf("server not preserved without --server: %q", ctx.Server)
	}
	if !ctx.TLS || ctx.CAFingerprint != "sha256:abcd" || ctx.CAFile != "/etc/rune/ca.pem" {
		t.Fatalf("TLS/pin dropped when --server omitted: %+v", ctx)
	}
	if ctx.Token != "new" {
		t.Errorf("token not updated: %q", ctx.Token)
	}
}

// `context set` must clear a stale pin on a server change too, sharing login's
// helper rather than carrying the old host's pin onto the new server.
func TestContextSetClearsPinOnServerChange(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: oldhost:7863
    token: old
    tls: true
    caFingerprint: "sha256:abcd"
    caFile: /etc/rune/ca.pem
`)
	cmd := newContextSetCmd()
	cmd.SetArgs([]string{"prod", "--server", "newhost:7863", "--token", "new"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context set: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Server != "newhost:7863" {
		t.Errorf("server not updated: %q", ctx.Server)
	}
	if ctx.CAFingerprint != "" || ctx.CAFile != "" {
		t.Fatalf("stale pin survived a context-set server change: fp=%q caFile=%q", ctx.CAFingerprint, ctx.CAFile)
	}
}

// tlsDecision applies the context's tls/pin only to the context's own server,
// honours a grpcs:// scheme on any target, and never reuses the pin for a
// different host.
func TestTLSDecision(t *testing.T) {
	const (
		ctxServer = "prodhost:7863"
		pin       = "sha256:abcd"
		caFile    = "/etc/rune/ca.pem"
	)
	cases := []struct {
		name       string
		target     string
		wantTLS    bool
		wantPin    string
		wantCAFile string
	}{
		{"same server inherits tls+pin", "prodhost:7863", true, pin, caFile},
		{"same server, case/port normalized", "PRODHOST", true, pin, caFile},
		{"different host keeps tls, drops pin", "otherhost:7863", true, "", ""},
		{"grpcs on different host: tls, no pin", "grpcs://otherhost:7863", true, "", ""},
		{"grpcs on same host keeps pin", "grpcs://prodhost:7863", true, pin, caFile},
		// What the installer prints for admin bootstrap on a new server.
		{"grpc to loopback stays plaintext", "grpc://localhost:7870", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTLS, gotPin, gotCA := tlsDecision(tc.target, ctxServer, true, pin, caFile, true)
			if gotTLS != tc.wantTLS || gotPin != tc.wantPin || gotCA != tc.wantCAFile {
				t.Errorf("tlsDecision(%q) = (%v,%q,%q), want (%v,%q,%q)",
					tc.target, gotTLS, gotPin, gotCA, tc.wantTLS, tc.wantPin, tc.wantCAFile)
			}
		})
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

// loginDialOptions uses the target context's TLS, forces TLS on (no pin) when
// the server changed but the context was TLS, and keeps plaintext otherwise.
func TestLoginDialOptions(t *testing.T) {
	tlsCtx := Context{Server: "prodhost:7863", TLS: true, CAFingerprint: "sha256:abcd", CAFile: "/ca.pem"}
	cases := []struct {
		name    string
		server  string
		tctx    Context
		wantTLS bool
		wantPin string
	}{
		{"same server keeps tls+pin", "prodhost:7863", tlsCtx, true, "sha256:abcd"},
		{"server change forces tls, drops pin", "newhost:7863", tlsCtx, true, ""},
		{"server change with only tls forces tls", "newhost:7863", Context{Server: "prodhost:7863", TLS: true}, true, ""},
		{"server change with only caFile forces tls", "newhost:7863", Context{Server: "prodhost:7863", CAFile: "/ca.pem"}, true, ""},
		{"server change on a plaintext context stays plaintext", "newhost:7863", Context{Server: "prodhost:7863"}, false, ""},
		{"new context (no stored server) does not force tls", "newhost:7863", Context{}, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := loginDialOptions(tc.server, tc.tctx, "tok")
			if o.UseTLS != tc.wantTLS || o.TLSPinSHA256 != tc.wantPin {
				t.Errorf("loginDialOptions(%q) tls=%v pin=%q, want tls=%v pin=%q",
					tc.server, o.UseTLS, o.TLSPinSHA256, tc.wantTLS, tc.wantPin)
			}
			if o.Token != "tok" {
				t.Errorf("token = %q", o.Token)
			}
		})
	}
}

// shouldWarnPlaintextSecret warns only for a plaintext, non-loopback dial that
// the target context hasn't opted out of with insecurePlaintext.
func TestShouldWarnPlaintextSecret(t *testing.T) {
	plain := &client.ClientOptions{Address: "remote:7863"}
	if !shouldWarnPlaintextSecret(plain, false) {
		t.Error("want a warning for a plaintext non-loopback secret dial")
	}
	if shouldWarnPlaintextSecret(plain, true) {
		t.Error("insecurePlaintext should suppress the secret warning")
	}
	if shouldWarnPlaintextSecret(&client.ClientOptions{Address: "remote:7863", UseTLS: true}, false) {
		t.Error("no warning when TLS is on")
	}
	if shouldWarnPlaintextSecret(&client.ClientOptions{Address: "127.0.0.1:7863"}, false) {
		t.Error("no warning for a loopback dial")
	}
}

// loginConnectError tailors the hint to why the cert was rejected and how the
// user authenticated, so every suggested command is runnable.
func TestLoginConnectError(t *testing.T) {
	untrusted := fmt.Errorf("dial: %w", x509.UnknownAuthorityError{})
	mismatch := fmt.Errorf("dial: %w", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "wrong"})

	// Verify path, TOFU: a runnable login + trust, carrying the credential flag.
	verify := loginConnectError("newhost:7863", "prod", "--token-stdin", false, false, untrusted).Error()
	if !strings.Contains(verify, "rune login prod --server newhost:7863 --token-stdin --no-verify") ||
		!strings.Contains(verify, "context trust prod") {
		t.Errorf("verify-path hint not runnable: %s", verify)
	}

	// Enroll/refresh can't re-run with --no-verify: must set + trust first.
	enroll := loginConnectError("newhost:7863", "prod", "", true, false, untrusted).Error()
	if !strings.Contains(enroll, "rune context set prod") || !strings.Contains(enroll, "context trust prod") {
		t.Errorf("enroll hint lacks the set+trust flow: %s", enroll)
	}
	if strings.Contains(enroll, "--no-verify") {
		t.Errorf("enroll hint wrongly suggests --no-verify: %s", enroll)
	}

	// A caFile was chosen: don't suggest pinning past the operator's CA.
	withCA := loginConnectError("newhost:7863", "prod", "--token <token>", false, true, untrusted).Error()
	if strings.Contains(withCA, "context trust") {
		t.Errorf("caFile case should not suggest trust: %s", withCA)
	}

	// A hostname mismatch is not a trust problem.
	hm := loginConnectError("newhost:7863", "prod", "--token-stdin", false, false, mismatch).Error()
	if strings.Contains(hm, "context trust") || !strings.Contains(hm, "different name") {
		t.Errorf("hostname mismatch got trust advice: %s", hm)
	}

	// Any non-cert failure stays generic.
	generic := loginConnectError("newhost:7863", "prod", "--token-stdin", false, false, errors.New("connection refused")).Error()
	if strings.Contains(generic, "context trust") {
		t.Errorf("a non-cert error should not get the trust hint: %s", generic)
	}
}

// The plaintext-credential warning in the verify path follows the LOGIN TARGET
// context, not the ambient current one: current "staging" opts into
// insecurePlaintext, target "prod" does not, so the warning must still appear.
func TestLoginVerifyWarnFollowsTargetContext(t *testing.T) {
	loginDialTimeout = 2 * time.Second
	t.Cleanup(func() { loginDialTimeout = 30 * time.Second })
	writeCLIConfig(t, `current-context: staging
contexts:
  staging:
    server: 127.0.0.1:7863
    insecurePlaintext: true
  prod:
    server: nonexistent.invalid:7863
    token: existing
`)
	cmd := newLoginCmd()
	var errBuf bytes.Buffer
	cmd.SetErr(&errBuf)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--token", "new"}) // verify path; dial then fails
	_ = cmd.Execute()
	if !strings.Contains(errBuf.String(), "plaintext gRPC to nonexistent.invalid:7863") {
		t.Fatalf("expected a plaintext-credential warning for target context prod, got: %q", errBuf.String())
	}
}

// The enroll/refresh secret warning likewise follows the target context.
func TestLoginEnrollWarnFollowsTargetContext(t *testing.T) {
	loginDialTimeout = 2 * time.Second
	t.Cleanup(func() { loginDialTimeout = 30 * time.Second })
	writeCLIConfig(t, `current-context: staging
contexts:
  staging:
    server: 127.0.0.1:7863
    insecurePlaintext: true
  prod:
    server: nonexistent.invalid:7863
`)
	cmd := newLoginCmd()
	var errBuf bytes.Buffer
	cmd.SetErr(&errBuf)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"prod", "--enroll", "code123"})
	_ = cmd.Execute()
	if !strings.Contains(errBuf.String(), "enrollment/refresh secret over plaintext gRPC to nonexistent.invalid:7863") {
		t.Fatalf("expected an enroll secret warning for target context prod, got: %q", errBuf.String())
	}
}

// A pin or CA file set on the context's own server implies TLS, even with
// tls unset — otherwise the client would dial plaintext and ignore the pin.
func TestPinImpliesTLS(t *testing.T) {
	if useTLS, pin, _ := tlsDecision("h:7863", "h:7863", false, "sha256:abcd", "", true); !useTLS || pin != "sha256:abcd" {
		t.Errorf("caFingerprint without tls: useTLS=%v pin=%q, want true + pin carried", useTLS, pin)
	}
	if useTLS, _, caFile := tlsDecision("h:7863", "h:7863", false, "", "/ca.pem", true); !useTLS || caFile != "/ca.pem" {
		t.Errorf("caFile without tls: useTLS=%v caFile=%q, want true + caFile carried", useTLS, caFile)
	}
	// The pin is scoped to the context's own server: an override to a different
	// host does not inherit it. TLS stays on, though — a pinned context asks for
	// TLS, so the override must not drop to plaintext.
	if useTLS, pin, _ := tlsDecision("other:7863", "h:7863", false, "sha256:abcd", "", true); !useTLS || pin != "" {
		t.Errorf("pin/TLS scope wrong on a different host: useTLS=%v pin=%q, want TLS on + no pin", useTLS, pin)
	}
}

// Setting caFingerprint by hand (no tls) must make the real dial use TLS with
// the pin, not send credentials in clear.
func TestContextPinWithoutTLSDialsTLS(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: 10.0.0.9:7863
    token: t
    caFingerprint: "sha256:abcd"
`)
	viper.Reset()
	t.Cleanup(viper.Reset)
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}
	opts := buildClientOptions("")
	if !opts.UseTLS {
		t.Error("a pinned context with tls unset dialed plaintext")
	}
	if opts.TLSPinSHA256 != "sha256:abcd" {
		t.Errorf("pin = %q, want it carried onto the dial", opts.TLSPinSHA256)
	}
}

// `context set --server grpcs://h` stores a stripped host:port plus an explicit
// tls: true, rather than dropping the scheme and the TLS intent with it.
func TestContextSetGrpcsSchemeSetsTLS(t *testing.T) {
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newContextSetCmd()
	cmd.SetArgs([]string{"prod", "--server", "grpcs://h:7863", "--token", "t"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context set: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Server != "h:7863" {
		t.Errorf("server = %q, want the scheme stripped to h:7863", ctx.Server)
	}
	if !ctx.TLS {
		t.Error("grpcs:// scheme did not set tls: true")
	}
}

// `rune login --server grpcs://h` stores the same stripped host:port + tls:true
// as `context set`, not the raw scheme.
func TestLoginGrpcsSchemeStoresStrippedTLS(t *testing.T) {
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newLoginCmd()
	cmd.SetArgs([]string{"prod", "--server", "grpcs://h:7863", "--token", "t", "--no-verify"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("login: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if ctx.Server != "h:7863" || !ctx.TLS {
		t.Fatalf("login stored server=%q tls=%v, want h:7863 + tls true", ctx.Server, ctx.TLS)
	}
}

// Config files written by the old `login` still hold a raw "grpcs://h" server
// with no tls field. The read path must keep dialing TLS with the pin — we do
// not rewrite the file on read.
func TestLegacyGrpcsConfigDialsTLS(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: grpcs://h:7863
    token: t
    caFingerprint: "sha256:abcd"
`)
	viper.Reset()
	t.Cleanup(viper.Reset)
	if err := loadCurrentContextIntoViper(); err != nil {
		t.Fatal(err)
	}
	opts := buildClientOptions("")
	if !opts.UseTLS || opts.TLSPinSHA256 != "sha256:abcd" {
		t.Errorf("legacy grpcs:// context: useTLS=%v pin=%q, want TLS on with the pin", opts.UseTLS, opts.TLSPinSHA256)
	}
	if opts.Address != "h:7863" {
		t.Errorf("dial address = %q, want the scheme stripped", opts.Address)
	}
}

// Clearing a pin on a server change must keep TLS on — the pin was the
// context's only TLS signal, so dropping it to plaintext would send the next
// token in clear.
func TestClearPinOnServerChangeKeepsTLS(t *testing.T) {
	ctx := clearPinOnServerChange(Context{Server: "h:7863", CAFingerprint: "sha256:abcd"}, "h2:7863", "prod")
	if ctx.CAFingerprint != "" {
		t.Errorf("pin not cleared: %q", ctx.CAFingerprint)
	}
	if !ctx.TLS {
		t.Error("TLS dropped to plaintext after clearing a pin on a server change")
	}
}

// A pin-only context that changes server must still dial the new host over TLS
// (unpinned) for the verify RPC, not plaintext.
func TestLoginDialOptionsForcesTLSOnPinOnlyChange(t *testing.T) {
	o := loginDialOptions("h2:7863", Context{Server: "h:7863", CAFingerprint: "sha256:abcd"}, "t")
	if !o.UseTLS {
		t.Error("pin-only context dialed a changed server in plaintext")
	}
	if o.TLSPinSHA256 != "" {
		t.Errorf("stale pin applied to the new host: %q", o.TLSPinSHA256)
	}
}

// Saving a pin-only context after a server change records tls: true.
func TestLoginPinOnlyServerChangeSavesTLS(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: h:7863
    token: old
    caFingerprint: "sha256:abcd"
`)
	cmd := newLoginCmd()
	cmd.SetArgs([]string{"prod", "--server", "h2:7863", "--token", "new", "--no-verify"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("login: %v", err)
	}
	cfg, err := loadContextConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := cfg.Contexts["prod"]
	if !ctx.TLS || ctx.CAFingerprint != "" {
		t.Fatalf("pin-only server change saved tls=%v pin=%q, want tls true + pin cleared", ctx.TLS, ctx.CAFingerprint)
	}
}

// A stored grpcs:// server means TLS even with tls unset, so an --api-server
// override to the same host (no scheme) must not downgrade to plaintext.
func TestTLSDecisionLegacyGrpcsCtxServer(t *testing.T) {
	useTLS, _, _ := tlsDecision("h:7863", "grpcs://h:7863", false, "", "", true)
	if !useTLS {
		t.Error("override to a legacy grpcs:// context's own host dialed plaintext")
	}
}

// Re-running context set with a bare host on a legacy grpcs:// context must not
// drop its TLS.
func TestContextSetOnLegacyGrpcsKeepsTLS(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: grpcs://h:7863
    token: t
`)
	cmd := newContextSetCmd()
	cmd.SetArgs([]string{"prod", "--server", "h:7863", "--token", "t2"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context set: %v", err)
	}
	cfg, _ := loadContextConfig()
	if !cfg.Contexts["prod"].TLS {
		t.Error("re-running context set on a legacy grpcs:// context dropped TLS")
	}
}

// Scheme detection is case-insensitive and covers https://; a bare host or a
// plaintext scheme is not TLS.
func TestSchemeIsTLS(t *testing.T) {
	for _, s := range []string{"grpcs://h", "GRPCS://h", "https://h", "HTTPS://h:7863"} {
		if !schemeIsTLS(s) {
			t.Errorf("%q should be a TLS scheme", s)
		}
	}
	for _, s := range []string{"h:7863", "grpc://h", "http://h", "localhost:7863"} {
		if schemeIsTLS(s) {
			t.Errorf("%q should not be a TLS scheme", s)
		}
	}
}

// `context set --server GRPCS://h` (upper-case scheme) still stores tls: true.
func TestContextSetUpperCaseGrpcsSetsTLS(t *testing.T) {
	writeCLIConfig(t, "contexts: {}\n")
	cmd := newContextSetCmd()
	cmd.SetArgs([]string{"prod", "--server", "GRPCS://h:7863", "--token", "t"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context set: %v", err)
	}
	cfg, _ := loadContextConfig()
	ctx := cfg.Contexts["prod"]
	if !ctx.TLS || ctx.Server != "h:7863" {
		t.Fatalf("GRPCS:// stored server=%q tls=%v, want h:7863 + tls true", ctx.Server, ctx.TLS)
	}
}

// A legacy grpcs:// context with no tls field must not drop to plaintext when
// its server is moved to a different host — the scheme's TLS signal carries
// over on save, just as an explicit tls: true would.
func TestContextSetLegacyGrpcsServerChangeKeepsTLS(t *testing.T) {
	writeCLIConfig(t, `current-context: prod
contexts:
  prod:
    server: grpcs://h:7863
    token: t
`)
	cmd := newContextSetCmd()
	cmd.SetArgs([]string{"prod", "--server", "h2:7863", "--token", "t2"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context set: %v", err)
	}
	cfg, _ := loadContextConfig()
	ctx := cfg.Contexts["prod"]
	if !ctx.TLS || ctx.Server != "h2:7863" {
		t.Fatalf("legacy grpcs:// host change saved server=%q tls=%v, want h2:7863 + tls true", ctx.Server, ctx.TLS)
	}
}

// A legacy grpcs:// context whose server changes must still dial the new host
// over TLS for the verify RPC, not send the token in clear.
func TestLoginDialOptionsForcesTLSOnLegacyGrpcsServerChange(t *testing.T) {
	o := loginDialOptions("h2:7863", Context{Server: "grpcs://h:7863"}, "t")
	if !o.UseTLS {
		t.Error("legacy grpcs:// context dialed a changed server in plaintext")
	}
}

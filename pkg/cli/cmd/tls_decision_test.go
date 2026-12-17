package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"

	"github.com/runestack/rune/pkg/api/client"
)

// tlsDecision's full truth table over representative address forms and context
// TLS settings, for an ordinary dial (allowLoopbackPlaintext=true). It pins the
// behaviours that matter: a context that asks for TLS — an explicit tls, a
// grpcs:// server, or a pin/CA — is dialed over TLS for every target; the one
// exception is an explicit grpc:///http:// to loopback, which stays plaintext so
// a local tunnel keeps working, unless that loopback target is the context's own
// server (then it stays TLS). A context with no TLS signal uses TLS only when the
// target itself names a TLS scheme.
func TestTLSDecision_TruthTable(t *testing.T) {
	type ctxcfg struct {
		name, server string
		tls          bool
		pin, ca      string
	}
	ctxs := []ctxcfg{
		{"plaintext", "host:7863", false, "", ""},
		{"tls:true", "host:7863", true, "", ""},
		{"pinned", "host:7863", false, "sha256:ab", ""},
		{"caFile", "host:7863", false, "", "/ca.pem"},
		{"grpcs server", "grpcs://host:7863", false, "", ""},
		{"grpc-loopback tls", "grpc://localhost:7863", true, "", ""},
	}
	// Target columns, in order.
	targets := []string{
		"", "host:7863", "other:7863",
		"grpcs://host:7863", "https://host:7863",
		"grpc://other:7863", "grpc://localhost:7863",
		"grpcs://localhost:7863", "localhost:7863",
	}
	// want[i] is the expected useTLS for ctxs[i] across targets, in column order.
	want := [][]bool{
		/* plaintext         */ {false, false, false, true, true, false, false, true, false},
		/* tls:true          */ {true, true, true, true, true, true, false, true, true},
		/* pinned            */ {true, true, true, true, true, true, false, true, true},
		/* caFile            */ {true, true, true, true, true, true, false, true, true},
		/* grpcs server      */ {true, true, true, true, true, true, false, true, true},
		/* grpc-loopback tls */ {true, true, true, true, true, true, true, true, true},
	}
	for i, c := range ctxs {
		for j, tgt := range targets {
			got, _, _ := tlsDecision(tgt, c.server, c.tls, c.pin, c.ca, true)
			if got != want[i][j] {
				t.Errorf("%s / %q: useTLS=%v, want %v", c.name, tgt, got, want[i][j])
			}
		}
	}
}

// The two behaviours that matter, stated directly: a TLS context dialing an
// override host is forced to TLS (the closed downgrade), and an explicit
// grpc://loopback from a TLS context stays plaintext (the preserved tunnel).
func TestTLSDecision_KeyCases(t *testing.T) {
	// tls:true context, --api-server override to a different host.
	if got, _, _ := tlsDecision("other:7863", "host:7863", true, "", "", true); !got {
		t.Error("a TLS context dialing an override host must use TLS")
	}
	// pinned context, override host — forced TLS, pin not carried.
	if got, _, pin := tlsDecision("other:7863", "host:7863", false, "sha256:ab", "", true); !got || pin != "" {
		t.Errorf("pinned context override: useTLS=%v pin=%q, want true and no carried pin", got, pin)
	}
	// tls:true context (prod), explicit grpc://loopback override — stays plaintext.
	if got, _, _ := tlsDecision("grpc://localhost:7863", "host:7863", true, "", "", true); got {
		t.Error("explicit grpc://loopback override should stay plaintext from a TLS context")
	}
	// But a context whose OWN server is grpc://localhost with tls:true dials TLS
	// when it dials itself (same && ctxTLS) — the exception must not flip it to
	// plaintext.
	if got, _, _ := tlsDecision("grpc://localhost:7863", "grpc://localhost:7863", true, "", "", true); !got {
		t.Error("a TLS grpc://localhost context dialing itself must stay TLS, not drop to plaintext")
	}
	// plaintext context, bare host — unchanged (plaintext).
	if got, _, _ := tlsDecision("host:7863", "host:7863", false, "", "", true); got {
		t.Error("a plaintext context must stay plaintext")
	}
	// A plaintext grpc:// to a non-loopback host from a TLS context is forced TLS —
	// the loopback exception must not widen to other hosts. (Fails if the
	// scheme-plaintext branch drops its isLoopbackAddress guard.)
	if got, _, _ := tlsDecision("grpc://other-host:7863", "host:7863", true, "", "", true); !got {
		t.Error("grpc:// to a non-loopback host from a TLS context must use TLS")
	}
}

// Login must never dial a TLS-asking context in plaintext, loopback included:
// it then stores the target as a tls:true context, so a plaintext dial persists
// an unreachable context and breaks every later command. The loopback
// exception is for ordinary dials (allowLoopbackPlaintext=true) only. These two
// cases are what makes the exception flag load-bearing — remove it and the
// login loopback case silently drops to plaintext.
func TestTLSDecision_LoginNeverPlaintextToLoopback(t *testing.T) {
	// Login (allowLoopbackPlaintext=false): grpc://loopback from a TLS context → TLS.
	if got, _, _ := tlsDecision("grpc://localhost:7863", "host:7863", true, "", "", false); !got {
		t.Error("login to grpc://loopback from a TLS context must use TLS, not plaintext")
	}
	// Ordinary dial (true), same inputs → plaintext (the preserved tunnel).
	if got, _, _ := tlsDecision("grpc://localhost:7863", "host:7863", true, "", "", true); got {
		t.Error("ordinary dial to grpc://loopback from a TLS context should stay plaintext")
	}
	// http://loopback login from a TLS context → TLS too.
	if got, _, _ := tlsDecision("http://127.0.0.1:7863", "host:7863", true, "", "", false); !got {
		t.Error("login to http://loopback from a TLS context must use TLS")
	}
}

// An existing config saved with a loose mode is tightened to 0600.
func TestSaveContextConfig_TightensExistingMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("current-context: x\ncontexts: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNE_CLI_CONFIG", path)
	if err := saveContextConfig(&ContextConfig{CurrentContext: "x", Contexts: map[string]Context{}}); err != nil {
		t.Fatalf("save: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
	}
}

func TestContextAsksTLS(t *testing.T) {
	cases := []struct {
		key, val string
		want     bool
	}{
		{"contexts.default.tls", "true", true},
		{"contexts.default.tls", "yes", true}, // YAML-truthy; viper.GetBool reads this as false
		{"contexts.default.tls", "on", true},
		{"contexts.default.tls", "no", false},
		{"contexts.default.caFingerprint", "sha256:ab", true},
		{"contexts.default.caFile", "/ca.pem", true},
		{"contexts.default.server", "grpcs://h:7863", true},
		{"contexts.default.server", "h:7863", false},
	}
	for _, c := range cases {
		viper.Reset()
		viper.Set(c.key, c.val)
		if got := contextAsksTLS(); got != c.want {
			t.Errorf("%s=%s: contextAsksTLS=%v, want %v", c.key, c.val, got, c.want)
		}
	}
	viper.Reset()
}

// contextTLSFlag must never read as "off" a value that viper.GetBool (the read
// it replaced) treats as "on" — otherwise a TLS context dials in clear. Covers tls: 1
// (an integer) and the yes/on strings GetBool misses. An environment variable
// cannot set this nested key (AutomaticEnv has no "." -> "_" replacer), so there
// is nothing to bind; the invariant below is what would protect it if one were
// ever added.
func TestContextTLSFlag_NeverBelowGetBool(t *testing.T) {
	const key = "contexts.default.tls"
	on := []any{true, "true", "t", "1", 1, "yes", "on", "y", "YES", " on "}
	for _, v := range on {
		viper.Reset()
		viper.Set(key, v)
		if !contextTLSFlag() {
			t.Errorf("tls=%#v (viper.GetBool=%v): contextTLSFlag=false, want true", v, viper.GetBool(key))
		}
	}
	off := []any{false, "false", "no", "off", "0", 0, ""}
	for _, v := range off {
		viper.Reset()
		viper.Set(key, v)
		if contextTLSFlag() {
			t.Errorf("tls=%#v: contextTLSFlag=true, want false", v)
		}
	}
	viper.Reset()
}

// loginDialOptions must pass allowLoopbackPlaintext=false: a TLS-asking context
// that logs in to a different loopback address given with a plaintext scheme is
// still dialed over TLS, never downgraded. Flipping that argument to true would
// drop this dial to plaintext — this test guards it. (The ordinary-dial path
// keeps the loopback carve-out, tested via tlsDecision with true.)
func TestLoginDialOptions_NeverDowngradesTLSContextToLoopbackPlaintext(t *testing.T) {
	tctx := Context{Server: "example.com:443", TLS: true}
	o := loginDialOptions("grpc://127.0.0.1:9000", tctx, "tok")
	if !o.UseTLS {
		t.Fatal("login dialed a TLS context in plaintext to a loopback target; it must force TLS")
	}
}

// The ordinary dial must read the context's tls flag through contextTLSFlag,
// which honours YAML's yes/on (viper.GetBool does not). Reading the raw
// viper.GetBool instead would leave a `tls: yes` context dialing in clear —
// this test fails if applyTLSOptions ever stops using contextTLSFlag.
func TestApplyTLSOptions_UsesContextTLSFlagForYesOn(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("contexts.default.server", "example.com:443")
	viper.Set("contexts.default.tls", "yes") // GetBool reads this false; contextTLSFlag true
	if viper.GetBool("contexts.default.tls") {
		t.Fatal("precondition: viper.GetBool should read \"yes\" as false")
	}
	var o client.ClientOptions
	applyTLSOptions(&o, "example.com:443")
	if !o.UseTLS {
		t.Fatal("ordinary dial ignored a tls: yes context; applyTLSOptions must use contextTLSFlag")
	}
}

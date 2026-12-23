package startup

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An ECR/GCP fromSecret whose secret carries no explicit credential is kept,
// not dropped: the node's IAM role or service account can still authenticate
// the pull. (A missing secret, or any other type, is still skipped.)
func TestProcessRegistryAuth_KeepsEcrWithoutCredential(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "ecr-sec", Namespace: "system", Type: "static", Data: map[string]string{"region": "us-east-1"},
	}))
	auth := map[string]any{"type": "ecr"}
	reg := config.DockerRegistryConfig{
		Name: "ecr", Registry: "123.dkr.ecr.us-east-1.amazonaws.com",
		Auth: config.DockerRegistryAuth{Type: "ecr", FromSecret: "ecr-sec"},
	}
	if err := processRegistryAuth(reg, secRepo, log.NewLogger(), auth); err != nil {
		t.Fatalf("ecr entry with no explicit credential should be kept, got: %v", err)
	}
	assert.Equal(t, "ecr", auth["type"])
}

// A GCP fromSecret whose secret carries no explicit credential is kept (the
// node's service account authenticates the pull), and a region beside it is
// preserved — the same exemption the ECR path gets.
func TestProcessRegistryAuth_KeepsGcpWithoutCredential(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "gcp-sec", Namespace: "system", Type: "static", Data: map[string]string{"note": "x"},
	}))
	auth := map[string]any{"type": "gcp", "region": "europe-west1"}
	reg := config.DockerRegistryConfig{
		Name: "gcp", Registry: "europe-west1-docker.pkg.dev",
		Auth: config.DockerRegistryAuth{Type: "gcp", Region: "europe-west1", FromSecret: "gcp-sec"},
	}
	if err := processRegistryAuth(reg, secRepo, log.NewLogger(), auth); err != nil {
		t.Fatalf("gcp entry with no explicit credential should be kept, got: %v", err)
	}
	assert.Equal(t, "gcp", auth["type"])
	assert.Equal(t, "europe-west1", auth["region"])
}

// A non-ECR/GCP fromSecret whose secret carries no usable credential is still
// skipped with an error.
func TestProcessRegistryAuth_SkipsBasicWithoutCredential(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "empty", Namespace: "system", Type: "static", Data: map[string]string{"region": "x"},
	}))
	auth := map[string]any{"type": "basic"}
	reg := config.DockerRegistryConfig{
		Name: "b", Registry: "b.example.com",
		Auth: config.DockerRegistryAuth{Type: "basic", FromSecret: "empty"},
	}
	if err := processRegistryAuth(reg, secRepo, log.NewLogger(), auth); err == nil {
		t.Fatal("basic entry with no usable credential should be skipped with an error")
	}
}

// An entry carrying both a fromSecret and an inline credential draws a warning:
// the inline value is ignored but still sits in the plaintext runefile.
func TestProcessRegistryAuth_WarnsOnBothCredentials(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "s", Namespace: "system", Type: "static", Data: map[string]string{"token": "tok"},
	}))
	tl := log.NewTestLogger()
	reg := config.DockerRegistryConfig{
		Name: "both", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{FromSecret: "s", Password: "inline"},
	}
	if err := processRegistryAuth(reg, secRepo, tl, map[string]any{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if !tl.AssertLogged(log.WarnLevel, "both fromSecret and an inline credential") {
		t.Fatal("expected a warning that fromSecret and an inline credential coexist")
	}
}

// A literal inline credential (no fromSecret) draws the startup hint pointing
// the operator at fromSecret — otherwise the plaintext exposure has no sign.
func TestProcessRegistryAuth_HintsOnLiteralCredential(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	tl := log.NewTestLogger()
	reg := config.DockerRegistryConfig{
		Name: "inline", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{Type: "basic", Username: "u", Password: "pw"},
	}
	if err := processRegistryAuth(reg, secRepo, tl, map[string]any{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if !tl.AssertLogged(log.WarnLevel, "literal credential in the runefile") {
		t.Fatal("expected the literal-credential-in-runefile hint")
	}
}

// An ${ENV} placeholder is not a literal credential — its value lives in the
// environment, not the runefile — so it draws no plaintext-credential hint.
func TestProcessRegistryAuth_HintSkipsEnvPlaceholder(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	tl := log.NewTestLogger()
	reg := config.DockerRegistryConfig{
		Name: "env", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{Type: "basic", Username: "u", Password: "${REG_PW}"},
	}
	if err := processRegistryAuth(reg, secRepo, tl, map[string]any{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if tl.AssertLogged(log.WarnLevel, "literal credential in the runefile") {
		t.Fatal("an ${ENV} placeholder must not be flagged as a literal credential")
	}
}

// A literal value in a bootstrap entry's inline data is plaintext on disk just
// like a direct credential, and draws the hint; an ${ENV} placeholder does not.
func TestProcessRegistryAuth_BootstrapDataLiteralHint(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)

	tlLit := log.NewTestLogger()
	regLit := config.DockerRegistryConfig{
		Name: "boot", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{FromSecret: "s", Bootstrap: true, Data: map[string]string{"token": "realpw"}},
	}
	if err := processRegistryAuth(regLit, secRepo, tlLit, map[string]any{}); err != nil {
		t.Fatalf("process literal: %v", err)
	}
	if !tlLit.AssertLogged(log.WarnLevel, "bootstrap data holds a literal credential") {
		t.Fatal("expected the literal-bootstrap-data hint")
	}

	t.Setenv("REG_PW", "fromenv")
	tlEnv := log.NewTestLogger()
	regEnv := config.DockerRegistryConfig{
		Name: "boot2", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{FromSecret: "s2", Bootstrap: true, Data: map[string]string{"token": "${REG_PW}"}},
	}
	if err := processRegistryAuth(regEnv, secRepo, tlEnv, map[string]any{}); err != nil {
		t.Fatalf("process env: %v", err)
	}
	if tlEnv.AssertLogged(log.WarnLevel, "bootstrap data holds a literal credential") {
		t.Fatal("an ${ENV} bootstrap value must not be flagged as a literal credential")
	}
}

// The plaintext-credential hints never put the credential value itself into the
// log line (message or any field) — that would copy the secret into the logs.
func TestProcessRegistryAuth_HintNeverLogsTheValue(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	const secret = "sup3r-s3cret-value"

	for _, reg := range []config.DockerRegistryConfig{
		{Name: "direct", Registry: "r.example.com", Auth: config.DockerRegistryAuth{Type: "token", Token: secret}},
		{Name: "boot", Registry: "r.example.com", Auth: config.DockerRegistryAuth{FromSecret: "s", Bootstrap: true, Data: map[string]string{"token": secret}}},
	} {
		tl := log.NewTestLogger()
		if err := processRegistryAuth(reg, secRepo, tl, map[string]any{}); err != nil {
			t.Fatalf("process %s: %v", reg.Name, err)
		}
		for _, e := range tl.GetEntries() {
			if strings.Contains(e.Message, secret) {
				t.Fatalf("%s: credential value leaked into a log message: %q", reg.Name, e.Message)
			}
			for _, f := range e.Fields {
				if strings.Contains(fmt.Sprintf("%v", f.Value), secret) {
					t.Fatalf("%s: credential value leaked into log field %q", reg.Name, f.Key)
				}
			}
		}
	}
}

// The map form of fromSecret resolves against the namespace it names, not the
// default "system": a secret that exists only in another namespace is found,
// and the same name is NOT silently read from system.
func TestProcessRegistryAuth_MapFormNamespaceHonored(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	require.NoError(t, secRepo.Create(context.Background(), &types.Secret{
		Name: "mysec", Namespace: "custom-ns", Type: "static", Data: map[string]string{"token": "ns-token"},
	}))

	auth := map[string]any{}
	reg := config.DockerRegistryConfig{
		Name: "r", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{FromSecret: map[string]any{"name": "mysec", "namespace": "custom-ns"}},
	}
	if err := processRegistryAuth(reg, secRepo, log.NewLogger(), auth); err != nil {
		t.Fatalf("map-form fromSecret in custom-ns should resolve, got: %v", err)
	}
	assert.Equal(t, "ns-token", auth["token"])

	// The same name without the namespace defaults to system, where it is absent.
	regSystem := config.DockerRegistryConfig{
		Name: "r2", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{FromSecret: "mysec"},
	}
	if err := processRegistryAuth(regSystem, secRepo, log.NewLogger(), map[string]any{}); err == nil {
		t.Fatal("a bare name must resolve against system, where mysec does not exist")
	}
}

// A plain username is an identifier, not a credential, so a literal username
// beside an ${ENV} password must not trip the plaintext-credential hint.
func TestProcessRegistryAuth_HintIgnoresPlainUsername(t *testing.T) {
	t.Setenv("REG_PW", "fromenv")
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	tl := log.NewTestLogger()
	reg := config.DockerRegistryConfig{
		Name: "boot", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{FromSecret: "s", Bootstrap: true,
			Data: map[string]string{"username": "alice", "password": "${REG_PW}"}},
	}
	if err := processRegistryAuth(reg, secRepo, tl, map[string]any{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if tl.AssertLogged(log.WarnLevel, "bootstrap data holds a literal credential") {
		t.Fatal("a plain username beside an ${ENV} password must not trip the hint")
	}
}

// The env-placeholder pattern is anchored: only a value that is nothing but a
// single ${NAME}/$NAME reference is exempt. A value that merely contains one
// (so part of it is plaintext on disk) is a literal and must still be flagged.
func TestIsLiteralCredentialValue_PlaceholderIsAnchored(t *testing.T) {
	exempt := []string{"${TOKEN}", "$TOKEN"}
	for _, v := range exempt {
		if isLiteralCredentialValue(v) {
			t.Errorf("%q is a bare placeholder and should not be flagged", v)
		}
	}
	literal := []string{"pre${TOKEN}", "${TOKEN}suf", "${A}${B}", "", "plainsecret"}
	for _, v := range literal {
		// "" is not a credential, but also not a placeholder; the function already
		// treats empty as not-literal, so skip it here.
		if v == "" {
			continue
		}
		if !isLiteralCredentialValue(v) {
			t.Errorf("%q contains plaintext (or isn't a bare placeholder) and must be flagged", v)
		}
	}
}

// A bootstrap-data key written in the runefile as awsSecretAccessKey reaches the
// literal-credential check lowercased by viper (awssecretaccesskey); it must
// still count as secret-bearing, while a plain identifier like region does not.
func TestHasLiteralCredentialData_LowercasedAwsKey(t *testing.T) {
	if !hasLiteralCredentialData(map[string]string{"awssecretaccesskey": "AKIAsecretliteral"}) {
		t.Fatal("a literal awsSecretAccessKey (lowercased by viper) must be flagged")
	}
	if hasLiteralCredentialData(map[string]string{"region": "us-east-1", "awsaccesskeyid": "AKIA..."}) {
		t.Fatal("a region or access-key id is an identifier, not a secret")
	}
}

// A literal password that merely contains a `$` (like "ab$cd", not an ${ENV}
// reference) is still plaintext on disk, so it must draw the hint — detecting
// placeholders by os.ExpandEnv equality would mangle it and miss the exposure.
func TestProcessRegistryAuth_HintFlagsDollarLiteral(t *testing.T) {
	st := newRegistryTestStore(t)
	secRepo := repos.NewSecretRepo(st)
	tl := log.NewTestLogger()
	reg := config.DockerRegistryConfig{
		Name: "inline", Registry: "r.example.com",
		Auth: config.DockerRegistryAuth{Type: "basic", Username: "u", Password: "ab$cd"},
	}
	if err := processRegistryAuth(reg, secRepo, tl, map[string]any{}); err != nil {
		t.Fatalf("process: %v", err)
	}
	if !tl.AssertLogged(log.WarnLevel, "literal credential in the runefile") {
		t.Fatal("a literal password containing `$` must still draw the hint")
	}
}

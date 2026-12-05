package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The production fixtures: every runefile section runed accepts, plus a
// registry with fromSecret and inline data. They must lint clean.
const productionRunefileYAML = `
server:
  grpc_address: ":7863"
  http_address: ":7861"
data_dir: /var/lib/rune
log:
  level: info
  format: json
auth:
  allow_remote_admin: false
networking:
  cluster_cidr: 10.96.0.0/16
  dev_mode: false
telemetry:
  metrics_addr: 127.0.0.1:9100
node:
  role: leader
ingress:
  http_addr: ":80"
  https_addr: ":443"
acme:
  directory: https://acme-v02.api.letsencrypt.org/directory
  email: ops@example.com
secret:
  encryption:
    enabled: true
    kek:
      source: file
      file: /var/lib/rune/kek.bin
  limits:
    max_object_bytes: 1048576
    max_key_name_length: 256
config:
  limits:
    max_object_bytes: 1048576
    max_key_name_length: 256
docker:
  api_version: "1.43"
  fallback_api_version: "1.43"
  negotiation_timeout_seconds: 3
  registries:
    - name: ghcr
      registry: ghcr.io
      auth:
        fromSecret: ghcr-pull
        bootstrap: true
        manage: update
        immutable: false
        data:
          username: bot
          password: ${GHCR_PAT}
`

// productionRunefileTOML is the same runefile in TOML, the format
// install-server.sh and the Terraform modules write.
const productionRunefileTOML = `
data_dir = "/var/lib/rune"

[server]
grpc_address = ":7863"
http_address = ":7861"

[log]
level = "info"
format = "json"

[auth]
allow_remote_admin = false

[networking]
cluster_cidr = "10.96.0.0/16"
dev_mode = false

[telemetry]
metrics_addr = "127.0.0.1:9100"

[node]
role = "leader"

[ingress]
http_addr = ":80"
https_addr = ":443"

[acme]
directory = "https://acme-v02.api.letsencrypt.org/directory"
email = "ops@example.com"

[secret.encryption]
enabled = true

[secret.encryption.kek]
source = "file"
file = "/var/lib/rune/kek.bin"

[secret.limits]
max_object_bytes = 1048576
max_key_name_length = 256

[config.limits]
max_object_bytes = 1048576
max_key_name_length = 256

[docker]
api_version = "1.43"
fallback_api_version = "1.43"
negotiation_timeout_seconds = 3

[[docker.registries]]
name = "ghcr"
registry = "ghcr.io"

[docker.registries.auth]
fromSecret = "ghcr-pull"
bootstrap = true
manage = "update"
immutable = false

[docker.registries.auth.data]
username = "bot"
password = "${GHCR_PAT}"
`

func lint(t *testing.T, name, body string) []Finding {
	t.Helper()
	return LintFile(writeRunefile(t, name, body), []byte(body))
}

func messages(fs []Finding) string {
	var b strings.Builder
	for _, f := range fs {
		b.WriteString(f.Message + "\n")
	}
	return b.String()
}

func TestLintFile_ProductionRunefilesAreClean(t *testing.T) {
	assert.Empty(t, lint(t, "runefile.yaml", productionRunefileYAML))
	assert.Empty(t, lint(t, "runefile.toml", productionRunefileTOML))
}

// Unknown keys are reported at every depth, judged the way runed judges
// them, with the YAML line of the key.
func TestLintFile_NestedUnknownKeys(t *testing.T) {
	body := `server:
  grpc_address: ":7863"
auth:
  allow_remote_admin: false
  token: abc
docker:
  registries:
    - name: ghcr
      registry: ghcr.io
      auth:
        type: token
        tokn: abc
`
	fs := lint(t, "runefile.yaml", body)
	byMsg := map[string]int{}
	for _, f := range fs {
		byMsg[f.Message] = f.Line
	}
	assert.Equal(t, 5, byMsg["unknown key 'auth.token': runed ignores it"], messages(fs))
	assert.Equal(t, 12, byMsg["unknown key 'docker.registries[0].auth.tokn': runed ignores it"], messages(fs))
	assert.Len(t, fs, 2, messages(fs))
}

func TestLintFile_TOMLUnknownKeyHasNoLine(t *testing.T) {
	fs := lint(t, "runefile.toml", "[server]\ngrpc_address = \":7863\"\ntls_enabeld = true\n")
	require.Len(t, fs, 1)
	assert.Equal(t, "unknown key 'server.tls_enabeld': runed ignores it", fs[0].Message)
	assert.Zero(t, fs[0].Line)
}

func TestLintFile_ValuesRunedRejects(t *testing.T) {
	fs := lint(t, "runefile.yaml", `log:
  level: verbose
  format: xml
docker:
  negotiation_timeout_seconds: -1
secret:
  encryption:
    enabled: true
    kek:
      source: vault
`)
	got := messages(fs)
	assert.Contains(t, got, "log.level: must be one of")
	assert.Contains(t, got, "log.format: must be one of json, text, pretty")
	assert.Contains(t, got, "docker.negotiation_timeout_seconds: cannot be negative")
	assert.Contains(t, got, "secret.encryption.kek.source: must be one of file, env, generated")
	assert.Len(t, fs, 4, got)
	for _, f := range fs {
		assert.NotZero(t, f.Line, f.Message)
	}
}

// runed fills in <data_dir>/kek.b64, so source=file without a path is fine.
func TestLintFile_KEKFileDefaults(t *testing.T) {
	assert.Empty(t, lint(t, "runefile.yaml", "secret:\n  encryption:\n    enabled: true\n    kek:\n      source: file\n"))
}

func TestLintFile_DecodeErrorIsAFinding(t *testing.T) {
	fs := lint(t, "runefile.yaml", "log:\n  level: info\nsecret:\n  encryption: on\n")
	require.Len(t, fs, 1)
	assert.Contains(t, fs[0].Message, "runefile")
	assert.Equal(t, 4, fs[0].Line, "line of secret.encryption")
}

// A legacy runefile is detected, and its dead sections reported.
func TestLintFile_LegacyRunefileIsLinted(t *testing.T) {
	body := "server:\n  grpc_address: \":7863\"\nclient:\n  timeout: 30s\nplugins:\n  dir: /x\n"
	got, err := IsRunefile("node.yaml", []byte(body))
	require.NoError(t, err)
	require.True(t, got)
	msgs := messages(lint(t, "node.yaml", body))
	assert.Contains(t, msgs, "unknown key 'client'")
	assert.Contains(t, msgs, "unknown key 'plugins'")
}

// A syntax error comes back with its line, for lint to report and --fix.
func TestIsRunefile_SyntaxError(t *testing.T) {
	_, err := IsRunefile("web.yaml", []byte("service:\n  name: web\n  image nginx\n    port: 80\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "line")
}

func TestIsRunefile(t *testing.T) {
	for _, tc := range []struct {
		name, file, body string
		want             bool
	}{
		{"named runefile", "runefile.yaml", "services: []\n", true},
		{"docker only", "registry.yaml", "docker:\n  registries: []\n", true},
		{"server and networking", "node.yaml", "server: {}\nnetworking: {}\n", true},
		{"toml section", "node.toml", "[storage]\ndefault_storage_class = \"local\"\n", true},
		{"castfile with only secret", "secret.yaml", "secret:\n  name: db\n  data:\n    pw: x\n", false},
		{"castfile service", "web.yaml", "service:\n  name: web\n  image: nginx\n", false},
		{"castfile with repeated keys", "app.yaml", "secrets:\n  - name: a\nsecrets:\n  - name: b\nservice:\n  name: web\n", false},
		{"invalid castfile using a runefile key", "web.yaml", "service:\n  name: web\nnode:\n  role: edge\n", false},
		{"castfile key among runefile sections", "web.yaml", "service:\n  name: web\nnode:\n  role: edge\ningress:\n  http_addr: \":80\"\n", false},
		{"legacy runefile", "node.yaml", "server: {}\nclient:\n  timeout: 30s\nplugins:\n  dir: /x\n", true},
		{"another tool's config", "application.yaml", "server:\n  port: 8080\nspring:\n  application:\n    name: api\n", false},
		{"runefile with a misspelled section", "node.yaml", "server: {}\nnetworking: {}\nobservabilty: {}\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IsRunefile(tc.file, []byte(tc.body))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

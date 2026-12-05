package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/store"
	"github.com/spf13/viper"
)

var (
	// DefaultGRPCPort is the default gRPC port for Rune (T9 keypad for RUNE -> 7863)
	DefaultGRPCPort = 7863
	// DefaultHTTPPort is the default HTTP port for Rune (T9 keypad for RUNE -> 7861)
	DefaultHTTPPort = 7861
)

type TLS struct {
	Enabled  bool   `yaml:"enabled"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// Hosts are extra names and addresses for the self-signed certificate
	// runed generates when Enabled is set without CertFile/KeyFile.
	Hosts []string `yaml:"hosts"`
}

type Server struct {
	GRPCAddr string `yaml:"grpc_address"`
	HTTPAddr string `yaml:"http_address"`
	TLS      TLS    `yaml:"tls"`
	// RequireTLS binds gRPC to 127.0.0.1 when TLS is off, so bearer tokens
	// never cross the network in clear. Defaults to false.
	RequireTLS bool `yaml:"require_tls"`
}

// UI configures the embedded web dashboard (RUNE-200). The dashboard is
// served from the HTTP server on Server.HTTPAddr under Path. When disabled
// the HTTP server is not started at all (no /ui, no /grpc transcoder).
type UI struct {
	// Enabled turns the dashboard (and the HTTP serving layer it rides
	// on) on or off. Defaults to true.
	Enabled bool `yaml:"enabled"`
	// Path is the mount point for the dashboard. Defaults to "/ui".
	Path string `yaml:"path"`
	// HandoffEnabled allows the `rune ui` CLI token-handoff flow
	// (POST /v1/ui/handoff/{code}). Defaults to true.
	HandoffEnabled bool `yaml:"handoff_enabled"`
	// HandoffTTL bounds the lifetime of a one-time handoff code.
	// Defaults to 60s.
	HandoffTTL time.Duration `yaml:"handoff_ttl"`
	// RequireTLS refuses to serve the UI over plaintext on a non-loopback
	// address: when true and TLS is off, the HTTP server binds 127.0.0.1
	// only and logs a warning. Defaults to true.
	RequireTLS bool `yaml:"require_tls"`
}

type Client struct {
	Timeout time.Duration `yaml:"timeout"`
	Retries int           `yaml:"retries"`
}

type Docker struct {
	APIVersion                string                 `yaml:"api_version"`
	FallbackAPIVersion        string                 `yaml:"fallback_api_version"`
	NegotiationTimeoutSeconds int                    `yaml:"negotiation_timeout_seconds"`
	LogMaxSize                string                 `yaml:"log_max_size"`
	LogMaxFile                int                    `yaml:"log_max_file"`
	Registries                []DockerRegistryConfig `yaml:"registries"`
}

// DockerRegistryConfig represents a registry entry in the runefile
type DockerRegistryConfig struct {
	Name     string             `yaml:"name"`
	Registry string             `yaml:"registry"`
	Auth     DockerRegistryAuth `yaml:"auth"`
}

// DockerRegistryAuth holds authentication configuration for a registry
type DockerRegistryAuth struct {
	Type       string            `yaml:"type"` // basic | token | dockerconfigjson | ecr | gcp
	Username   string            `yaml:"username"`
	Password   string            `yaml:"password"`
	Token      string            `yaml:"token"`
	Region     string            `yaml:"region"`
	FromSecret any               `yaml:"fromSecret"` // string or {name,namespace}
	Bootstrap  bool              `yaml:"bootstrap"`
	Manage     string            `yaml:"manage"` // create|update|ignore
	Immutable  bool              `yaml:"immutable"`
	Data       map[string]string `yaml:"data"` // inline source (env-expanded)
}

type Resources struct {
	CPU struct {
		DefaultRequest string `yaml:"default_request"`
		DefaultLimit   string `yaml:"default_limit"`
	} `yaml:"cpu"`
	Memory struct {
		DefaultRequest string `yaml:"default_request"`
		DefaultLimit   string `yaml:"default_limit"`
	} `yaml:"memory"`
}

type Log struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

type Auth struct {
	APIKeys          string `yaml:"api_keys"`
	Provider         string `yaml:"provider"`
	Token            string `yaml:"token"`
	AllowRemoteAdmin bool   `yaml:"allow_remote_admin"`

	// RUNE-201 session tuning. Zero values fall back to the built-in defaults
	// (15m access, 30d sliding refresh, 30s rotation grace).
	SessionAccessTTL   time.Duration `yaml:"session_access_ttl"`
	SessionRefreshTTL  time.Duration `yaml:"session_refresh_ttl"`
	SessionGraceWindow time.Duration `yaml:"session_grace_window"`
}

type SecretEncryption struct {
	Enabled bool      `yaml:"enabled"`
	KEK     KEKConfig `yaml:"kek"`
}

type KEKConfig struct {
	Source     string `yaml:"source"`
	File       string `yaml:"file"`
	Passphrase struct {
		Enabled bool   `yaml:"enabled"`
		Env     string `yaml:"env"`
	} `yaml:"passphrase"`
}

type Plugins struct {
	Dir     string   `yaml:"dir"`
	Enabled []string `yaml:"enabled"`
}

// Networking holds the networking-layer settings (RUNE-040..067).
//
// runed currently reads these via viper.GetString("networking.*")
// directly in cmd/runed/main.go rather than through the Config
// unmarshal path, but the fields are declared here so that the
// runefile schema-of-record stays complete (and so the lint-side
// parity test stays bidirectional). If/when the runed boot path
// migrates to reading these off Config, no further struct work is
// needed.
type Networking struct {
	ClusterCIDR string `yaml:"cluster_cidr"`
	DevMode     bool   `yaml:"dev_mode"`
}

// Telemetry holds the metrics endpoint configuration. See note on
// Networking above for the viper-direct-vs-unmarshal status.
type Telemetry struct {
	MetricsAddr string `yaml:"metrics_addr"`
}

// Node holds per-node placement metadata (edge / worker / leader).
// See note on Networking above.
type Node struct {
	Role string `yaml:"role"`
}

// Ingress holds the bind addresses for the edge ingress (RUNE-067).
// See note on Networking above.
type Ingress struct {
	HTTPAddr  string `yaml:"http_addr"`
	HTTPSAddr string `yaml:"https_addr"`
}

// ACME holds the Let's Encrypt directory + contact email used by the
// edge ingress (RUNE-067). See note on Networking above.
type ACME struct {
	Directory string `yaml:"directory"`
	Email     string `yaml:"email"`
}

// Storage holds operator-facing configuration for the storage
// subsystem. The runefile schema is:
//
//	storage:
//	  defaultStorageClass: local       # name of the cluster-default class
//	                                    # ("" disables the cluster default;
//	                                    # missing storageClassName then errors)
//	  preserveOnDelete: false          # when true, the local driver demotes
//	                                    # reclaimPolicy:delete to retain
//	  allowCreateMissing: false        # plumbing only; enforced by drivers
//	  drivers:
//	    local:
//	      localVolumeRoot: /var/lib/rune/volumes
//	    local-host:
//	      hostPathAllowlist: ["/srv/rune"]
//
// Keys under `drivers` are driver names registered with the storage
// driver registry. Values are passed verbatim to Driver constructors
// via OrchestratorOptions.StorageDriverConfigs; missing entries fall
// back to the driver's own defaults.
type Storage struct {
	// DefaultStorageClass selects which StorageClass is marked
	// Default:true at orchestrator boot. *string so the empty-string
	// case ("no cluster default — error on missing storageClassName")
	// is distinguishable from "unset → keep built-in default".
	DefaultStorageClass *string `yaml:"defaultStorageClass,omitempty"`

	// PreserveOnDelete, when true, converts ReclaimPolicy:delete to
	// retain for volumes provisioned by the in-tree "local" driver.
	// Useful for single-node dev clusters where accidental rm -rf is
	// unrecoverable.
	PreserveOnDelete bool `yaml:"preserveOnDelete,omitempty"`

	// AllowCreateMissing, when true, lets drivers auto-create missing
	// host paths instead of failing validation. Plumbed through to the
	// driver layer; per-driver enforcement is a separate slice.
	AllowCreateMissing bool `yaml:"allowCreateMissing,omitempty"`

	Drivers map[string]map[string]any `yaml:"drivers,omitempty"`
}

// Observability holds the native observability (RuneSight) subsystem config.
// Mirrors pkg/types.ObservabilityConfig. The runefile schema is:
//
//	observability:
//	  enabled: true
//	  backend: embedded        # embedded | clickhouse | loki
//	  retention_days: 7
//	  loki:                    # only for backend: loki
//	    url: http://loki:3100
//	    tenant_id: ""
//	  clickhouse:              # only for backend: clickhouse
//	    dsn: clickhouse://user:pass@host:9000/runesight
//	    database: runesight
//	    table: logs
//	    auto_migrate: true
//	    storage_policy: ""     # server-side policy naming hot+s3 volumes
//	    s3_volume: s3
//	    hot_days: 0            # move parts older than N days to s3_volume
type Observability struct {
	// Enabled turns the agent forwarder + log store on. Default false
	// (opt-in): a bare install stays on the live ephemeral log stream.
	Enabled bool `yaml:"enabled,omitempty"`

	// Backend selects the log store: embedded (default), clickhouse, or loki.
	Backend string `yaml:"backend,omitempty"`

	// RetentionDays bounds record age: the embedded store's sweep, and the
	// ClickHouse table's DELETE TTL. 0 => backend default. Loki manages its
	// own retention server-side.
	RetentionDays int `yaml:"retention_days,omitempty"`

	// Loki configures the loki backend.
	Loki LokiConfig `yaml:"loki,omitempty"`

	// ClickHouse configures the clickhouse backend, including S3 tiering.
	ClickHouse ClickHouseConfig `yaml:"clickhouse,omitempty"`
}

// LokiConfig is the runefile block for the loki backend. Loki is
// object-storage-native, so there is no tiering here — point Loki itself at a
// bucket; this block only says where Loki is.
type LokiConfig struct {
	// URL is the Loki HTTP endpoint (e.g. http://loki:3100).
	URL string `yaml:"url,omitempty"`
	// TenantID is sent as X-Scope-OrgID for multi-tenant Loki.
	TenantID string `yaml:"tenant_id,omitempty"`
}

// ClickHouseConfig is the runefile block for the clickhouse backend.
// ClickHouse is local-disk-first; long retention is S3 *tiering*: a TTL
// move-to-volume against a server-configured storage policy (the policy and
// its S3 credentials live in ClickHouse server config, not here).
type ClickHouseConfig struct {
	// DSN is the connection string (clickhouse://user:pass@host:9000/db).
	DSN string `yaml:"dsn,omitempty"`
	// Database is the target database (default "runesight").
	Database string `yaml:"database,omitempty"`
	// Table is the target log table (default "logs").
	Table string `yaml:"table,omitempty"`
	// AutoMigrate creates the database/table on first connect. Default true
	// (zero-config); set false when operators manage the schema themselves.
	AutoMigrate bool `yaml:"auto_migrate,omitempty"`
	// StoragePolicy is the server-configured policy naming the hot + s3
	// volumes. Empty disables tiering.
	StoragePolicy string `yaml:"storage_policy,omitempty"`
	// S3Volume is the volume within StoragePolicy that aged parts move to
	// (default "s3").
	S3Volume string `yaml:"s3_volume,omitempty"`
	// HotDays moves parts older than this to S3Volume. 0 keeps all parts on
	// the hot disk.
	HotDays int `yaml:"hot_days,omitempty"`
}

type Config struct {
	Server    Server    `yaml:"server"`
	UI        UI        `yaml:"ui"`
	DataDir   string    `yaml:"data_dir"`
	Client    Client    `yaml:"client"`
	Docker    Docker    `yaml:"docker"`
	Namespace string    `yaml:"namespace"`
	Auth      Auth      `yaml:"auth"`
	Resources Resources `yaml:"resources"`
	Log       Log       `yaml:"log"`
	Secret    struct {
		Encryption SecretEncryption `yaml:"encryption"`
		Limits     store.Limits     `yaml:"limits"`
	} `yaml:"secret"`
	ConfigResource struct {
		Limits store.Limits `yaml:"limits"`
	} `yaml:"config"`
	Plugins    Plugins    `yaml:"plugins"`
	Networking Networking `yaml:"networking"`
	Telemetry  Telemetry  `yaml:"telemetry"`
	Node       Node       `yaml:"node"`
	Ingress    Ingress    `yaml:"ingress"`
	ACME       ACME       `yaml:"acme"`
	Storage    Storage    `yaml:"storage"`

	// Observability is the native observability (RuneSight) subsystem
	// config. When Enabled, runed wires the log store + agent forwarder.
	Observability Observability `yaml:"observability"`

	// FailedInstanceRetention controls how long failed-but-preserved
	// instance containers stick around for postmortem (logs, exec --debug)
	// before the reconciler evicts them. See FailedInstanceRetention for
	// individual knobs and defaults.
	FailedInstanceRetention FailedInstanceRetention `yaml:"failed_instance_retention"`
}

// FailedInstanceRetention configures the reconciler's failed-instance GC.
// When an instance enters the Failed state, the runner stops (but does not
// remove) its container so operators can inspect it via `rune logs` and
// `rune exec --debug`. This struct bounds the resulting disk and container-
// slot growth.
type FailedInstanceRetention struct {
	// PerServiceCap is the maximum number of Failed instances to retain
	// per service before the oldest is evicted. 0 disables the cap.
	PerServiceCap int `yaml:"per_service_cap"`

	// TTL is the maximum age of a Failed instance before it is evicted,
	// regardless of cap. 0 disables TTL (only the cap applies).
	TTL time.Duration `yaml:"ttl"`

	// SnapshotLogBytes is the upper bound on the per-instance log
	// snapshot we capture into Instance.LastLogs at eviction time, so
	// `rune logs --previous` still has output to show after the
	// container is gone. 0 disables snapshotting.
	SnapshotLogBytes int `yaml:"snapshot_log_bytes"`
}

func Default() *Config {
	return &Config{
		Server:    Server{GRPCAddr: fmt.Sprintf(":%d", DefaultGRPCPort), HTTPAddr: fmt.Sprintf(":%d", DefaultHTTPPort)},
		UI:        UI{Enabled: true, Path: "/ui", HandoffEnabled: true, HandoffTTL: 60 * time.Second, RequireTLS: true},
		DataDir:   defaultDataDir(),
		Client:    Client{Timeout: 30 * time.Second, Retries: 3},
		Docker:    Docker{FallbackAPIVersion: "1.43", NegotiationTimeoutSeconds: 3},
		Namespace: "default",
		Log:       Log{Level: "info", Format: "text"},
		Secret: struct {
			Encryption SecretEncryption `yaml:"encryption"`
			Limits     store.Limits     `yaml:"limits"`
		}{
			// Default to file-based KEK with path derived from DataDir at runtime
			// so we can auto-generate on first run without root.
			Encryption: SecretEncryption{Enabled: true, KEK: KEKConfig{Source: "file", File: ""}},
			Limits:     store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
		},
		ConfigResource: struct {
			Limits store.Limits `yaml:"limits"`
		}{Limits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}},
		// AutoMigrate defaults on so the analytical backend works zero-config;
		// a runefile `auto_migrate: false` overrides it for operator-managed
		// schemas.
		Observability: Observability{ClickHouse: ClickHouseConfig{AutoMigrate: true}},
		FailedInstanceRetention: FailedInstanceRetention{
			PerServiceCap:    3,
			TTL:              1 * time.Hour,
			SnapshotLogBytes: 200_000,
		},
	}
}

func defaultDataDir() string {
	home, _ := os.UserHomeDir()
	if home == "" {
		return "./data"
	}
	// prefer /var/lib/rune if exists and writable
	if st, err := os.Stat("/var/lib"); err == nil && st.IsDir() {
		return "/var/lib/rune"
	}
	return filepath.Join(home, ".rune")
}

// ValidateKEK rejects KEK settings that are declared but not implemented, so
// an operator who believes a protection is on is told it is not rather than
// silently getting none. Passphrase-derived KEKs are not implemented (no KDF
// in the tree); see runestack/rune#324.
func (c *Config) ValidateKEK() error {
	if c.Secret.Encryption.KEK.Passphrase.Enabled {
		return fmt.Errorf("secret.encryption.kek.passphrase.enabled is not implemented " +
			"(no passphrase-derived KEK exists); remove it or use secret.encryption.kek.source file/env/generated — see rune#324")
	}
	return nil
}

func (c *Config) KEKOptions() *crypto.KEKOptions {
	return &crypto.KEKOptions{
		Source:   crypto.KEKSource(c.Secret.Encryption.KEK.Source),
		FilePath: c.Secret.Encryption.KEK.File,
		EnvVar:   "RUNE_MASTER_KEY",
		// Generate on first run if using file source and the file is missing,
		// or when Source is explicitly set to "generated".
		GenerateIfMissing: c.Secret.Encryption.KEK.Source == "generated" ||
			(c.Secret.Encryption.KEK.Source == "file" && c.Secret.Encryption.KEK.File != ""),
	}
}

// Load reads the runefile at path into Default(). A missing file is not an
// error; a file that does not parse, or does not decode into Config, is.
func Load(path string) (*Config, error) {
	cfg, _, err := LoadWithUnknownKeys(path)
	return cfg, err
}

// readElsewhere are runefile keys with no Config field, read through viper
// elsewhere: the docker modes by pkg/runner/manager, debug and pretty by
// runed's flag resolution, from_secret (an alias of fromSecret) by the
// registry bootstrap in pkg/api/service, and an inline dockerconfigjson by
// pkg/runner/docker/registryauth. They are valid, so they must not be
// reported as unknown. Slice indexes are dropped before the lookup.
var readElsewhere = map[string]bool{
	"debug":                              true,
	"pretty":                             true,
	"docker.registries.auth.from_secret": true,
	"docker.registries.auth.dockerconfigjson": true,
	"docker.secret_dir_mode":                  true,
	"docker.secret_file_mode":                 true,
	"docker.config_dir_mode":                  true,
	"docker.config_file_mode":                 true,
	"docker.disable_ambient_registry_auth":    true,
}

var sliceIndex = regexp.MustCompile(`\[\d+\]`)

// LoadWithUnknownKeys is Load, plus the keys in the file that nothing reads,
// sorted. A misspelled key otherwise falls back to its default with no sign
// anything is wrong. Unknown keys are not an error: a rolled-back runed must
// still start on a runefile written for a newer one.
func LoadWithUnknownKeys(path string) (*Config, []string, error) {
	v := viper.New()
	v.SetConfigFile(path)
	if path == "" {
		v.SetConfigName("runefile")
		v.SetConfigType("yaml")
		v.AddConfigPath(".")          // Local development override
		v.AddConfigPath("/etc/rune/") // System-wide production config
	}
	cfg := Default()
	if err := v.ReadInConfig(); err != nil {
		// Only absence means "use the defaults". A file that is there but
		// does not parse must not quietly become a default config, TLS off.
		var notFound viper.ConfigFileNotFoundError
		if errors.As(err, &notFound) || errors.Is(err, fs.ErrNotExist) {
			return cfg, nil, nil
		}
		return nil, nil, fmt.Errorf("runefile %s: %w", path, err)
	}
	// Decode against the `yaml` struct tags — they are the runefile
	// schema-of-record. Viper's default decoder matches `mapstructure`
	// tags (which these structs don't declare) and falls back to
	// case-insensitive field-name matching, which silently drops every
	// multi-word snake_case key (handoff_ttl, retention_days, data_dir,
	// ...). Viper's default decode hooks (string→duration, string→slice)
	// are preserved; only the tag name changes.
	var md mapstructure.Metadata
	if err := v.Unmarshal(cfg, func(dc *mapstructure.DecoderConfig) {
		dc.TagName = "yaml"
		dc.Metadata = &md
	}); err != nil {
		return nil, nil, fmt.Errorf("runefile %s: %w", v.ConfigFileUsed(), err)
	}
	var unknown []string
	for _, k := range md.Unused {
		if !readElsewhere[sliceIndex.ReplaceAllString(k, "")] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	return cfg, unknown, nil
}

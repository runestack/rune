package types

import (
	"encoding/json"
	"time"
)

// Secret represents a securely stored piece of sensitive data.
type Secret struct {
	// Unique identifier for the secret
	ID string `json:"id" yaml:"id"`

	// Human-readable name for the secret (DNS-1123 unique name within a namespace)
	Name string `json:"name" yaml:"name"`

	// Namespace the secret belongs to
	Namespace string `json:"namespace" yaml:"namespace"`

	// Type of secret (static or dynamic)
	Type string `json:"type" yaml:"type"`

	// Static data (encrypted at rest, only for static secrets)
	Data map[string]string `json:"-" yaml:"-"` // Not serialized, stored encrypted separately

	// DataKeys is the sorted list of keys present in Data. It is populated
	// by metadata-only API responses (Get, List) so callers can see the
	// shape of a secret without learning its values. Reveal responses
	// populate both Data and DataKeys.
	DataKeys []string `json:"dataKeys,omitempty" yaml:"dataKeys,omitempty"`

	// Engine configuration for dynamic secrets
	Engine *SecretEngine `json:"engine,omitempty" yaml:"engine,omitempty"`

	// Rotation configuration
	Rotation *RotationPolicy `json:"rotation,omitempty" yaml:"rotation,omitempty"`

	// Current version number
	Version int `json:"version" yaml:"version"`

	// Creation timestamp
	CreatedAt time.Time `json:"createdAt" yaml:"createdAt"`

	// Last update timestamp
	UpdatedAt time.Time `json:"updatedAt" yaml:"updatedAt"`

	// Last rotation timestamp
	LastRotated *time.Time `json:"lastRotated,omitempty" yaml:"lastRotated,omitempty"`

	// OwnedBy is the system ownership stamp set when a runeset release manages
	// this secret. Distinct from user data; used for GC and drift detection.
	// See _docs/plugins/RUNESET_STATEFUL_RELEASES.md.
	OwnedBy *OwnedBy `json:"ownedBy,omitempty" yaml:"ownedBy,omitempty"`

	// Unreadable marks an in-memory, metadata-only placeholder for a stored
	// record the current master key cannot decrypt: its plaintext fields (name,
	// owner, version) are real but Data is absent. It is transient (never
	// stored) and exists so list/display can show the record while every write
	// path refuses it — writing one back would overwrite the real ciphertext
	// with empty data.
	Unreadable bool `json:"-" yaml:"-"`
}

// StoredSecret is the persisted encrypted form of a Secret
type StoredSecret struct {
	// Name of the secret
	Name string `json:"name"`

	// Namespace of the secret
	Namespace string `json:"namespace"`

	// Version of the secret
	Version int `json:"version"`

	// Creation timestamp
	CreatedAt time.Time `json:"createdAt"`

	// Last update timestamp
	UpdatedAt time.Time `json:"updatedAt"`

	// Ciphertext of the secret
	Ciphertext []byte `json:"ciphertext"`

	// Wrapped DEK of the secret
	WrappedDEK []byte `json:"wrappedDEK"`

	// OwnedBy is the system ownership stamp. It is plaintext metadata (NOT part
	// of the encrypted payload) so a runeset release's ownership of a secret
	// survives storage and is visible to drift/adoption checks. Round-tripped by
	// encryptSecret/decryptSecret. See RUNESET_STATEFUL_RELEASES.md.
	OwnedBy *OwnedBy `json:"ownedBy,omitempty"`
}

// SecretEngine defines a dynamic secret engine configuration.
type SecretEngine struct {
	// Name of the engine to use (references a SecretsEngine resource)
	Name string `json:"name" yaml:"name"`

	// Role or profile to use with the engine (engine-specific)
	Role string `json:"role,omitempty" yaml:"role,omitempty"`

	// Engine-specific configuration for this secret
	Config map[string]interface{} `json:"config,omitempty" yaml:"config,omitempty"`
}

// MarshalSecretPayload serializes a secret INCLUDING Data for trusted
// transport (the release Cast payload path). Secret.Data is json:"-" so it
// never leaks through ordinary API marshaling — but a rendered cast payload
// must carry the values to the server, or every cast secret arrives empty.
// UnmarshalSecretPayload is the symmetric decode.
func MarshalSecretPayload(s *Secret) ([]byte, error) {
	return json.Marshal(secretPayload{Secret: s, Data: s.Data})
}

// UnmarshalSecretPayload decodes a secret serialized by MarshalSecretPayload,
// restoring the Data map that plain unmarshaling would drop.
func UnmarshalSecretPayload(b []byte) (*Secret, error) {
	var p struct {
		Secret
		Data map[string]string `json:"data,omitempty"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	p.Secret.Data = p.Data
	return &p.Secret, nil
}

// secretPayload is the wire shape for MarshalSecretPayload: the secret plus
// an explicit data field shadowing the json:"-" original.
type secretPayload struct {
	*Secret
	Data map[string]string `json:"data,omitempty"`
}

// RotationPolicy defines when and how to rotate a secret.
type RotationPolicy struct {
	// Interval between rotations (e.g., "30d", "90d")
	Interval string `json:"interval" yaml:"interval"`

	// Actions to take after rotation
	OnRotate []RotationAction `json:"onRotate,omitempty" yaml:"onRotate,omitempty"`
}

// RotationAction defines an action to take after secret rotation.
type RotationAction struct {
	// Services to reload (send SIGHUP)
	ReloadServices []string `json:"reloadServices,omitempty" yaml:"reloadServices,omitempty"`

	// Services to restart (rolling restart)
	RestartServices []string `json:"restartServices,omitempty" yaml:"restartServices,omitempty"`

	// Job to run
	RunJob string `json:"runJob,omitempty" yaml:"runJob,omitempty"`
}

// SecretsEngine represents a configured secrets engine.
type SecretsEngine struct {
	// Unique identifier for the engine
	ID string `json:"id" yaml:"id"`

	// Human-readable name for the engine
	Name string `json:"name" yaml:"name"`

	// Namespace the engine belongs to
	Namespace string `json:"namespace" yaml:"namespace"`

	// Type of engine (builtin, function, plugin)
	Type string `json:"type" yaml:"type"`

	// For function-based engines, the reference to the function
	Function string `json:"function,omitempty" yaml:"function,omitempty"`

	// For plugin-based engines, the path to the plugin executable
	Path string `json:"path,omitempty" yaml:"path,omitempty"`

	// Engine-wide configuration
	Config map[string]interface{} `json:"config,omitempty" yaml:"config,omitempty"`

	// Creation timestamp
	CreatedAt time.Time `json:"createdAt" yaml:"createdAt"`

	// Last update timestamp
	UpdatedAt time.Time `json:"updatedAt" yaml:"updatedAt"`
}

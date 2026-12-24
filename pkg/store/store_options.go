package store

import (
	"fmt"
	"strings"
	"sync"

	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/types"
)

// StoreOptions configure the core store
type StoreOptions struct {
	// Path is the directory path for Badger (if separate from Open arg)
	Path string

	// SecretEncryptionEnabled toggles secret at-rest encryption availability
	SecretEncryptionEnabled bool

	// KEKOptions configures loading the master key for wrapping secret DEKs
	KEKOptions *crypto.KEKOptions

	// KEKBytes is a precomputed KEK for tests
	KEKBytes []byte

	// KEKGate, when set, carries the startup verdict on the master key and is
	// shared (by pointer) with every SecretRepo built from this store, so the
	// refusal is enforced the same way whichever subsystem holds the repo.
	KEKGate *SecretKeyGate

	// MinFreeDiskMB is the free space below which the store's DiskGuard
	// refuses new things. 0 turns it off, nil means the default.
	MinFreeDiskMB *int

	// Limits for secrets and configs
	SecretLimits Limits
	ConfigLimits Limits
}

// SecretKeyGate carries the startup verdict on the secret master key. Until Set
// is called it reports usable, so a store with no gate (tests, the startup probe
// itself) is never blocked. runed decides the verdict once, before any subsystem
// reads a secret: when the configured key can decrypt at least one stored secret
// (or there are none), the key is usable; when it decrypts none while secrets
// exist, or is absent/unreadable with secrets present, it is marked unusable and
// every secret read and write is refused with reason. Nothing is persisted, so a
// later correct key is never locked out.
type SecretKeyGate struct {
	mu     sync.RWMutex
	set    bool
	usable bool
	reason string

	unreadable int
}

// Set records the startup verdict. Called once, before serving. reason says
// what is wrong and, after the first ". ", what to do about it.
func (g *SecretKeyGate) Set(usable bool, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.set = true
	g.usable = usable
	g.reason = reason
}

// Blocked returns the operator-facing reason when secret operations must be
// refused, or "" when they may proceed. A nil or undecided gate never blocks.
func (g *SecretKeyGate) Blocked() string {
	if g == nil {
		return ""
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.set && !g.usable {
		return g.reason
	}
	return ""
}

// SetUnreadable records how many stored secrets a usable key couldn't decrypt.
// Called once, before serving.
func (g *SecretKeyGate) SetUnreadable(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.unreadable = n
}

// Warnings reports what the startup check of the master key found, for
// `rune status`.
func (g *SecretKeyGate) Warnings() []types.Warning {
	if g == nil {
		return nil
	}
	if reason := g.Blocked(); reason != "" {
		w := types.Warning{Code: "secrets-blocked", Error: true}
		w.Message, w.Action, _ = strings.Cut(reason, ". ")
		return []types.Warning{w}
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.unreadable == 0 {
		return nil
	}
	// The key that opens these can't be the advice: with it, the others would
	// be unreadable. Nor can `rune secret set`, which reads the old value.
	return []types.Warning{{
		Code:    "secrets-unreadable",
		Message: fmt.Sprintf("%d of the stored secrets couldn't be read with the master key when runed started", g.unreadable),
		Action:  "runed's log names them. Cast each one again, replace it with `rune secret update`, or delete it. They are counted again when runed restarts",
	}}
}

// Limits defines per-resource limits. The yaml tags are the runefile keys
// under [secret.limits] and [config.limits]; without them the decoder only
// matched the run-together field names, so the documented keys were ignored.
type Limits struct {
	MaxObjectBytes   int `yaml:"max_object_bytes"`
	MaxKeyNameLength int `yaml:"max_key_name_length"`
}

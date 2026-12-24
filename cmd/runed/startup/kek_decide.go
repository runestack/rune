package startup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// decideSecretKey runs once at startup, with the store open and before any
// subsystem reads a secret, and reports whether the configured master key may
// be used. It never stops the daemon and never records anything: a missing or
// wrong key leaves everything else serving (ingress, DNS, running services) and
// only blocks secret reads and writes until the key is restored and runed
// restarted. Because nothing is persisted, a later correct key is never locked
// out — the same check simply runs again next start.
//
// The key is usable when it decrypts at least one stored secret, or when there
// are no stored secrets (a new key is generated for an empty store with none,
// so first installs still start). It is unusable when it decrypts none while
// secrets exist, or is absent/unreadable with secrets present; reason is the
// operator-facing explanation. A store read failure is treated as unusable
// rather than a crash, so a transient store problem does not strand the daemon.
// The caller sets the verdict on gate; this only leaves the number of secrets
// that a usable key can't open there.
func decideSecretKey(ctx context.Context, st store.Store, cfg *config.Config, gate *store.SecretKeyGate, logger log.Logger) (key []byte, usable bool, reason string) {
	opts := *cfg.KEKOptions()

	// A generated source has no persistent key to check: mint one here and hand
	// it to every repo so they all share the same ephemeral key (rather than
	// each lazily minting its own, which would make one repo's writes
	// unreadable to another).
	if opts.Source == crypto.KEKSourceGenerated {
		k, err := crypto.LoadKEK(opts)
		if err != nil {
			logger.Error("Could not generate an ephemeral secret master key", log.Err(err))
			return nil, false, "could not generate an ephemeral secret master key; see runed's log and restart runed"
		}
		return k, true, ""
	}
	// An unset/unknown source means secrets are unconfigured; there is nothing to
	// check and no key to hand out.
	if opts.Source != crypto.KEKSourceFile && opts.Source != crypto.KEKSourceEnv {
		return nil, true, ""
	}
	where := kekLocation(opts)

	// Count stored secrets as raw records rather than a typed list: one record
	// with a damaged field would fail a typed ListAll and, at startup, block
	// every secret — worse than before the gate, where the sound ones still
	// worked. The per-record decrypt probe below tolerates a damaged record too.
	var rawSecrets []json.RawMessage
	if err := st.ListAll(ctx, types.ResourceTypeSecret, &rawSecrets); err != nil {
		logger.Error("Could not read stored secrets to check the master key", log.Err(err))
		return nil, false, "could not read stored secrets to check the master key; restart runed once the store is readable"
	}
	total := len(rawSecrets)

	key, keyErr := crypto.LoadKEK(opts)
	keyMissing := errors.Is(keyErr, crypto.ErrKEKMissing)

	switch {
	case keyErr != nil && !keyMissing:
		// Present but unreadable (corrupt, wrong length, bad base64). The
		// location and raw error go to the log, not to the broadly-readable
		// reason that every blocked secret op surfaces to callers.
		logger.Error("The secret master key could not be read", log.Str("keyAt", where), log.Err(keyErr))
		return nil, false, "the secret master key can't be read; reads and writes are blocked. runed's log says why; fix that and restart runed"

	case keyMissing && total > 0:
		logger.Error("The secret master key is missing while encrypted secrets exist", log.Str("keyExpectedAt", where), log.Int("secrets", total))
		return nil, false, "the secret master key is missing; secret reads and writes are blocked. Restore the key and restart runed; its log says where it belongs"

	case keyMissing && total == 0:
		// Nothing to strand: generate a key for an empty store. A generated key
		// can only be persisted to a file; an env-sourced key must be provided.
		if opts.Source != crypto.KEKSourceFile || opts.FilePath == "" {
			return nil, false, fmt.Sprintf("no secret master key is set; set %s and restart runed before using secrets", opts.EnvVar)
		}
		genOpts := opts
		genOpts.GenerateIfMissing = true
		k, err := crypto.LoadOrGenerateKEK(genOpts)
		if err != nil {
			logger.Error("Could not create a secret master key", log.Str("keyAt", where), log.Err(err))
			return nil, false, "could not create a secret master key; see runed's log, set one and restart runed"
		}
		logger.Info("Generated a new secret master key", log.Str("file", opts.FilePath))
		return k, true, ""

	case total == 0:
		// Key present and there is nothing to decrypt yet.
		return key, true, ""

	default:
		// Key present with secrets stored: it must open at least one, or it is
		// the wrong key and writing under it would strand the real secrets.
		return probeKeyAgainstStoredSecrets(ctx, st, key, where, total, gate, logger)
	}
}

// probeKeyAgainstStoredSecrets checks a present key against existing secrets: it
// must decrypt at least one, or it is the wrong key and writing under it would
// strand the real secrets. A warning lists any individual records the key can't
// open while others can; those stay unavailable until their own key is restored.
// Damaged records (ones that don't deserialize at all) are counted apart: when
// every record is damaged the key is not at fault, so the operator is pointed at
// the store rather than told to restore a different key.
func probeKeyAgainstStoredSecrets(ctx context.Context, st store.Store, key []byte, where string, total int, gate *store.SecretKeyGate, logger log.Logger) ([]byte, bool, string) {
	probe := repos.NewSecretRepo(st, repos.WithKEKBytes(key))
	readable, unreadable, damaged, _, err := probe.ProbeDecryptable(ctx)
	if err != nil {
		logger.Error("Could not check stored secrets against the master key", log.Err(err))
		return nil, false, "could not check stored secrets against the master key; restart runed once the store is readable"
	}
	if len(damaged) > 0 {
		logger.Error("Some stored secret records are damaged and cannot be read", log.Str("keyAt", where), log.Any("records", damaged))
	}
	if readable == 0 {
		// Nothing opened. If every record that failed is damaged (none is merely
		// the wrong key), it is a store problem, not a key mismatch — don't send
		// the operator to restore a different key.
		if len(unreadable) == 0 && len(damaged) > 0 {
			return nil, false, "stored secret records are damaged and can't be read; this is not a key problem. runed's log names them — restore the store from backup or remove the damaged records, then restart runed"
		}
		logger.Error("The secret master key cannot decrypt any stored secret", log.Str("keyAt", where), log.Int("secrets", total))
		return nil, false, "the secret master key doesn't fit the stored secrets; reads and writes are blocked. Restore the correct key and restart runed"
	}
	gate.SetUnreadable(len(unreadable))
	if len(unreadable) > 0 {
		logger.Warn("Some stored secrets cannot be decrypted with the current master key and are unavailable until the key they were written with is restored", log.Any("secrets", unreadable))
	}
	return key, true, ""
}

func kekLocation(opts crypto.KEKOptions) string {
	switch opts.Source {
	case crypto.KEKSourceFile:
		return fmt.Sprintf("file %s", opts.FilePath)
	case crypto.KEKSourceEnv:
		return fmt.Sprintf("environment variable %s", opts.EnvVar)
	default:
		return string(opts.Source)
	}
}

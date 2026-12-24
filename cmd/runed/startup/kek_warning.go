package startup

import (
	"context"
	"fmt"

	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// warnOfUnreadableSecrets logs which secrets the key in use can't open, and
// leaves their number on gate for `rune status`. Damaged records don't count,
// because no key opens them.
func warnOfUnreadableSecrets(ctx context.Context, st store.Store, source crypto.KEKSource, key []byte, gate *store.SecretKeyGate, logger log.Logger) {
	switch source {
	case crypto.KEKSourceFile, crypto.KEKSourceEnv, crypto.KEKSourceGenerated:
	default:
		// Without the value: it could be the key itself, in the wrong place.
		msg := `secrets can't be read or written: secret.encryption.kek.source is not "file", "env" or "generated"`
		logger.Error(msg)
		gate.SetWarning(types.Warning{Code: "secrets-blocked", Error: true, Message: msg, Action: "Correct it in the runefile and restart runed"})
		return
	}

	readable, unreadable, _, _, err := repos.NewSecretRepo(st, repos.WithKEKBytes(key)).ProbeDecryptable(ctx)
	if err != nil {
		logger.Error("Could not count the secrets that the master key can't open", log.Err(err))
		return
	}
	if len(unreadable) == 0 {
		return
	}
	logger.Warn("Some stored secrets cannot be decrypted with the current master key and are unavailable until the key they were written with is restored", log.Any("secrets", unreadable))

	w := types.Warning{
		Code:    "secrets-unreadable",
		Message: fmt.Sprintf("%d of %d stored secrets couldn't be read with the master key when runed started", len(unreadable), readable+len(unreadable)),
		// Not `rune secret set`, which needs the old value.
		Action: "runed's log names them. Cast each one again, replace it with `rune secret update`, or delete it. " +
			"If you have a key that opens more of them, restore that one first. They are counted again when runed restarts",
	}
	if source == crypto.KEKSourceGenerated {
		w.Message = fmt.Sprintf("%d of %d stored secrets couldn't be read when runed started, because it makes a new master key at every start", len(unreadable), readable+len(unreadable))
		// Any other source refuses a key that opens none of the stored secrets.
		w.Action = "Set secret.encryption.kek.source to \"file\" or \"env\" with the key they were written with, and restart runed. " +
			"If that key is lost, delete all secrets before the restart and cast them again after it"
	}
	gate.SetWarning(w)
}

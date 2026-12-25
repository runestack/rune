package startup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
)

// mustOpenStore runs startup phases 3-4 (RUNE-313): the state store, the
// dev-mode storage overlay, and the registry-secret bootstrap.
//
// Ordering constraint: the registry bootstrap resolves credentials into the
// runner manager's in-memory holder, which runnerManager.Initialize() reads
// from apiServer.Start(). It must therefore complete before the control-plane
// phase, not merely "before runner construction".
func mustOpenStore(b *boot) *controlPlane {
	logger := b.logger
	resolvedRunefile := b.runefile
	closers := b.closers

	appCfg, err := loadRunefile(logger, resolvedRunefile)
	if err != nil {
		logger.Error("Runefile does not decode", log.Str("path", resolvedRunefile), log.Err(err))
		os.Exit(1)
	}
	// Fail closed on KEK settings that are declared but do nothing, rather
	// than letting an operator believe a key protection is active (rune#324).
	if err := appCfg.ValidateKEK(); err != nil {
		logger.Error("Invalid secret-encryption configuration", log.Err(err))
		os.Exit(1)
	}

	// The gate is shared (by pointer) with every SecretRepo built from this
	// store, so the startup verdict on the master key is enforced the same way
	// whichever subsystem reads or writes a secret. It is created before the
	// store opens and decided just below, before any secret is touched.
	keyGate := &store.SecretKeyGate{}
	stateStore, _, err := openStateStore(logger, appCfg, b.flags.DataDir, keyGate)
	if err != nil {
		logger.Error("Failed to open state store", log.Err(err))
		os.Exit(1)
	}
	closers.push("state-store", func() { stateStore.Close() })

	// Dev-mode storage overlay: when --dev-mode is on, force the
	// local/local-host drivers into a laptop-friendly layout —
	// allowCreateMissing=true and a default ~/.rune/volumes root
	// that's mkdir'able under the developer's home (the production
	// /var/lib/rune/volumes default usually requires root). Operator
	// config wins; we never overwrite explicit values. Independent of the key
	// decision, so it runs either way.
	if b.flags.DevMode && appCfg != nil {
		applyDevModeStorageOverlay(&appCfg.Storage, logger)
	}

	// Decide the master key, publish the verdict to the gate, hand a usable key
	// to the store, and bootstrap registry auth only when the key is usable. This
	// is the one block that makes the key gate real, so it lives in a tested
	// function; a registry-bootstrap failure is fatal, a missing/wrong key is not.
	// (Registry auth resolves into the in-memory holder the runner reads.)
	if err := secretKeyStartup(b.ctx, stateStore, appCfg, keyGate, logger, func() error {
		return bootstrapAndResolveRegistryAuth(appCfg, stateStore, logger)
	}); err != nil {
		logger.Error("Failed to bootstrap/resolve registry auth", log.Err(err))
		os.Exit(1)
	}

	return &controlPlane{store: stateStore, cfg: appCfg}
}

// loadRunefile decodes the runefile. A key nothing reads is logged, not
// fatal: it is usually a typo, and the setting it meant is at its default.
func loadRunefile(logger log.Logger, path string) (*config.Config, error) {
	appCfg, unknown, err := config.LoadWithUnknownKeys(path)
	if err != nil {
		return nil, err
	}
	if len(unknown) > 0 {
		logger.Error("Runefile keys are not recognised and have no effect",
			log.Str("path", path), log.Str("keys", strings.Join(unknown, ", ")))
	}
	return appCfg, nil
}

// secretKeyStartup is the block that makes the key gate real: it decides whether
// the configured master key may be used, publishes the verdict to keyGate
// (shared by pointer with every SecretRepo built from the store), hands a usable
// key to the store so no repo re-reads the key file on first use, and bootstraps
// registry auth only when the key is usable. bootstrapRegistries is injected so
// this is testable without a real registry. It returns an error only for a
// registry-bootstrap failure (fatal to the caller); a missing or wrong key is
// not an error — it blocks secret reads/writes and leaves the rest serving.
func secretKeyStartup(ctx context.Context, st store.Store, appCfg *config.Config, keyGate *store.SecretKeyGate, logger log.Logger, bootstrapRegistries func() error) error {
	keyBytes, keyUsable, keyReason := decideSecretKey(ctx, st, appCfg, logger)
	keyGate.Set(keyUsable, keyReason)
	if keyUsable && len(keyBytes) == 32 {
		// Set before the first SecretRepo is built (registry bootstrap below), so
		// none re-reads the key file — which could mint a new key if the file was
		// swapped while runed ran, stranding the secrets written under it.
		st.SetKEKBytes(keyBytes)
	}
	if !keyUsable {
		logger.Error("Secret master key unavailable — secret reads and writes are blocked until runed is restarted with the key restored", log.Str("reason", keyReason))
		logger.Warn("Starting without registry credentials because the secret master key is unavailable", log.Str("reason", keyReason))
		return nil
	}
	// Registry credentials are secrets, so resolve them only with a usable key,
	// and only after it is set on the store.
	if err := bootstrapRegistries(); err != nil {
		return err
	}
	// After the bootstrap, because that writes unreadable registry secrets again.
	warnOfUnreadableSecrets(ctx, st, crypto.KEKSource(appCfg.Secret.Encryption.KEK.Source), keyBytes, keyGate, logger)
	return nil
}

// privateDir creates path for runed's use only, and closes an existing one to
// other users.
//
// The data dir around it stays open, because volumes live there too and may
// belong to other users.
func privateDir(logger log.Logger, path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return closeToOthers(logger, path, os.Geteuid())
}

// closeToOthers narrows a directory that uid owns to its owner, and never
// widens it. It only warns about one owned by somebody else: uid may be
// getting in through the very permissions this would remove, and chmod can
// still succeed, because the systemd unit gives runed CAP_FOWNER.
func closeToOthers(logger log.Logger, path string, uid int) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode&0o077 == 0 {
		return nil
	}
	was := log.Str("mode", fmt.Sprintf("%04o", mode))
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != uid {
		logger.Warn("Other users may be able to open this directory; runed doesn't own it, so it left it as it is. To close it, make the user runed runs as its owner, then restart runed",
			log.Str("path", path), was)
		return nil
	}
	if err := os.Chmod(path, mode&0o700); err != nil {
		logger.Warn("Other users may be able to open this directory; runed could not close it",
			log.Str("path", path), was, log.Err(err))
		return nil
	}
	logger.Info("Closed directory to other users", log.Str("path", path), was)
	return nil
}

func openStateStore(logger log.Logger, appCfg *config.Config, dataDirPath string, keyGate *store.SecretKeyGate) (store.Store, string, error) {
	storeDir := filepath.Join(dataDirPath, "store")
	if err := privateDir(logger, storeDir); err != nil {
		return nil, storeDir, fmt.Errorf("create data dir: %w", err)
	}
	if appCfg.Secret.Encryption.KEK.Source == "file" && appCfg.Secret.Encryption.KEK.File == "" {
		appCfg.Secret.Encryption.KEK.File = filepath.Join(dataDirPath, "kek.b64")
	}
	st := store.NewBadgerStoreWithOptions(logger, store.StoreOptions{
		Path:                    storeDir,
		SecretEncryptionEnabled: appCfg.Secret.Encryption.Enabled,
		KEKOptions:              appCfg.KEKOptions(),
		KEKGate:                 keyGate,
		SecretLimits:            appCfg.Secret.Limits,
		ConfigLimits:            appCfg.ConfigResource.Limits,
		MinFreeDiskMB:           appCfg.MinFreeDiskMB,
	})
	if err := st.Open(storeDir); err != nil {
		return nil, storeDir, err
	}
	return st, storeDir, nil
}

// applyDevModeStorageOverlay mutates the operator-provided Storage
// config so the local storage drivers run cleanly on a developer
// laptop under --dev-mode:
//
//   - allowCreateMissing defaults to true on the local-host driver when unset
//     (so MyService.volumes hostPath: ~/proj/data auto-mkdirs instead
//     of failing with ErrInvalidConfig).
//   - ~/.rune/volumes is appended to local-host.hostPathAllowlist if
//     not already present, giving services a default writable area.
//   - local.localVolumeRoot defaults to ~/.rune/volumes when unset
//     (production default is /var/lib/rune/volumes which usually
//     requires root on Linux and never exists on macOS).
//
// Operator-provided values always win — every key is only filled in
// when the operator left it unset. Callers should only invoke this
// when b.flags.DevMode is true.
func applyDevModeStorageOverlay(s *config.Storage, logger log.Logger) {
	if s == nil {
		return
	}
	if s.Drivers == nil {
		s.Drivers = make(map[string]map[string]any, 2)
	}

	home, _ := os.UserHomeDir()
	devVolRoot := ""
	if home != "" {
		devVolRoot = filepath.Join(home, ".rune", "volumes")
	}

	// local-host driver overlay.
	hostCfg := s.Drivers["local-host"]
	if hostCfg == nil {
		hostCfg = make(map[string]any, 2)
	}
	if _, _, set := lookupFold(hostCfg, "allowCreateMissing"); !set {
		hostCfg["allowCreateMissing"] = true
	}
	if devVolRoot != "" {
		allowKey, raw, ok := lookupFold(hostCfg, "hostPathAllowlist")
		var allow []any
		if ok {
			if existing, ok2 := raw.([]any); ok2 {
				allow = existing
			} else if existing, ok2 := raw.([]string); ok2 {
				allow = make([]any, 0, len(existing))
				for _, v := range existing {
					allow = append(allow, v)
				}
			}
		}
		present := false
		for _, v := range allow {
			if s, ok := v.(string); ok && s == devVolRoot {
				present = true
				break
			}
		}
		if !present {
			allow = append(allow, devVolRoot)
		}
		hostCfg[allowKey] = allow
	}
	s.Drivers["local-host"] = hostCfg

	// local (managed) driver overlay.
	if devVolRoot != "" {
		mgr := s.Drivers["local"]
		if mgr == nil {
			mgr = make(map[string]any, 1)
		}
		if _, _, set := lookupFold(mgr, "localVolumeRoot"); !set {
			mgr["localVolumeRoot"] = devVolRoot
		}
		s.Drivers["local"] = mgr
	}

	_, root, _ := lookupFold(s.Drivers["local"], "localVolumeRoot")
	_, allowCreate, _ := lookupFold(hostCfg, "allowCreateMissing")
	logger.Info("Dev-mode storage overlay applied",
		log.Any("local_volume_root", root),
		log.Any("allow_create_missing", allowCreate))
}

// lookupFold finds name in a driver config map ignoring case, because viper
// lowercases runefile keys while the overlay and drivers spell them in
// camelCase. It returns the key as stored, so a write replaces the
// operator's entry instead of adding a second one beside it. With no match
// the returned key is name itself.
func lookupFold(m map[string]any, name string) (string, any, bool) {
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return k, v, true
		}
	}
	return name, nil, false
}

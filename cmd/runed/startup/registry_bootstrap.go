package startup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/docker/registryauth"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// bootstrapAndResolveRegistryAuth creates/updates referenced Secrets from the
// runefile config and resolves fromSecret references and ${ENV} placeholders
// into the runner manager's in-memory holder for the image puller. It never
// writes resolved credentials back to viper, so viper's docker.registries stays
// exactly as the operator wrote it and no admin registry edit can serialize a
// resolved secret into the plaintext runefile.
func bootstrapAndResolveRegistryAuth(cfg *config.Config, st store.Store, logger log.Logger) error {
	if cfg == nil {
		return nil
	}
	regs := cfg.Docker.Registries
	if len(regs) == 0 {
		return nil
	}
	// For bootstrap we need encryption; if store opts don't include KEK, proceed but secrets won't be encrypted in memory store.
	secRepo := repos.NewSecretRepo(st)

	// Non-nil even if every entry is skipped: a configured-but-all-bad node must
	// still hand the holder an (empty) slice so the puller never silently falls
	// back to viper's unresolved docker.registries. A skipped registry is simply
	// absent here — missing, not served with its unresolved entry.
	outRegs := make([]map[string]any, 0, len(regs))
	for _, r := range regs {
		entry := map[string]any{
			"name":     r.Name,
			"registry": r.Registry,
		}
		auth := map[string]any{}
		// Copy simple fields
		if r.Auth.Type != "" {
			auth["type"] = r.Auth.Type
		}
		if r.Auth.Region != "" {
			auth["region"] = r.Auth.Region
		}

		// A registry whose credentials can't be resolved is skipped with an
		// error, not fatal: one misconfigured registry must not stop runed from
		// starting (its pulls fail or go anonymous at pull time, as before).
		if err := processRegistryAuth(r, secRepo, logger, auth); err != nil {
			logger.Error("Skipping registry: could not resolve its credentials",
				log.Str("registry", r.Name), log.Err(err))
			continue
		}

		entry["auth"] = auth
		outRegs = append(outRegs, entry)
	}

	// Hand the resolved credentials to the runner manager's in-memory holder
	// rather than viper. viper's docker.registries stays exactly as the
	// operator wrote it (fromSecret refs, ${ENV} placeholders, inline values),
	// so an admin registry edit's viper.WriteConfig never writes a resolved
	// secret into the plaintext runefile.
	manager.SetResolvedRegistries(outRegs)
	return nil
}

// envPlaceholder matches a value that is nothing but a single ${NAME} or $NAME
// reference, whose value lives in the environment rather than on disk.
var envPlaceholder = regexp.MustCompile(`^\$(\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)

// isLiteralCredentialValue reports whether v is a real secret value written
// straight into the runefile rather than an ${ENV} reference. Anything non-empty
// that is not a bare placeholder is a literal — including a value that merely
// contains a `$` (e.g. a password like "ab$cd"), which os.ExpandEnv would mangle
// and so must not be used as the test.
func isLiteralCredentialValue(v string) bool {
	return v != "" && !envPlaceholder.MatchString(v)
}

// secretBearingDataKey reports whether a bootstrap-data key holds a secret (vs.
// an identifier like username or region). Only a literal under one of these
// keys is plaintext credential exposure worth a warning. The match is
// case-insensitive: viper lowercases keys it loads from the runefile, so a
// file-provided awsSecretAccessKey arrives as awssecretaccesskey.
func secretBearingDataKey(k string) bool {
	switch strings.ToLower(k) {
	case "password", "pass", "token", "tok", ".dockerconfigjson", "awssecretaccesskey", "awssessiontoken":
		return true
	}
	return false
}

// hasLiteralCredentialData reports whether any secret-bearing bootstrap data
// value is a literal credential (not an ${ENV} placeholder). A plain username
// never trips it.
func hasLiteralCredentialData(data map[string]string) bool {
	for k, v := range data {
		if secretBearingDataKey(k) && isLiteralCredentialValue(v) {
			return true
		}
	}
	return false
}

// processRegistryAuth handles the authentication for a single registry entry:
// it resolves a fromSecret reference or expands inline ${ENV} fields into the
// in-memory auth map, warns about plaintext credentials, and bootstraps a secret
// from inline data when asked.
func processRegistryAuth(r config.DockerRegistryConfig, secRepo *repos.SecretRepo, logger log.Logger, auth map[string]any) error {
	// Handle fromSecret cases. The string form accepts any canonical
	// ResourceRef (bare name, "secret:name", FQDN, full URI); the map
	// form remains for explicit {name, namespace}. Namespace defaults
	// to "system" when not specified.
	var fromSecretName string
	var fromSecretNS string
	switch v := r.Auth.FromSecret.(type) {
	case string:
		if v != "" {
			rr, err := types.ParseResourceRefWithDefaults(v, types.ResourceTypeSecret, "system")
			if err != nil {
				return err
			}
			fromSecretName = rr.Name
			fromSecretNS = rr.Namespace
		}
	case map[string]any:
		if n, ok := v["name"].(string); ok {
			fromSecretName = n
		}
		if ns, ok := v["namespace"].(string); ok {
			fromSecretNS = ns
		}
	}

	if fromSecretName != "" {
		if fromSecretNS == "" {
			fromSecretNS = "system"
		}
		// An entry that names a secret AND carries an inline credential is a
		// mistake: the inline value is ignored (fromSecret wins) but it still
		// sits in the plaintext runefile. Warn so the operator removes and
		// rotates it; never edit their runefile for them.
		if r.Auth.Username != "" || r.Auth.Password != "" || r.Auth.Token != "" {
			logger.Warn("Registry entry has both fromSecret and an inline credential; "+
				"the inline value is ignored but remains in the plaintext runefile — "+
				"remove it and rotate the credential",
				log.Str("registry", r.Name))
		}
		// A bootstrap entry's inline `data` is the seed used to create the secret;
		// a literal value there is plaintext on disk just like a direct credential.
		// An ${ENV} placeholder is fine — its value is not stored in the runefile.
		if r.Auth.Bootstrap && hasLiteralCredentialData(r.Auth.Data) {
			logger.Warn("Registry bootstrap data holds a literal credential in the runefile; use ${ENV} placeholders so the value is not stored on disk",
				log.Str("registry", r.Name))
		}
		// Bootstrap if requested
		if r.Auth.Bootstrap {
			if err := bootstrapRegistrySecret(fromSecretNS, fromSecretName, r.Auth, secRepo, logger); err != nil {
				return err
			}
		}
		// Resolve secret now
		if err := resolveRegistrySecret(fromSecretNS, fromSecretName, secRepo, logger, auth); err != nil {
			// A present-but-empty secret on an ECR/GCP entry is not fatal: the
			// node's IAM role or service account can still authenticate the pull,
			// so keep the entry (type and region are already set) instead of
			// dropping it. A missing secret, or any other type, is still skipped.
			if t, _ := auth["type"].(string); errors.Is(err, errNoUsableCredential) && (t == "ecr" || t == "gcp") {
				logger.Warn("Registry secret carries no explicit credential; keeping the entry to pull through the node's role",
					log.Str("registry", r.Name), log.Str("type", t))
				return nil
			}
			return err
		}
	} else {
		// A literal password or token written straight into the runefile is a
		// plaintext credential on disk. The entry still works, but there is
		// otherwise no sign of the exposure, so point the operator at fromSecret.
		// An ${ENV} placeholder is not a literal — its value stays in the
		// environment, not the runefile — so it draws no warning.
		if isLiteralCredentialValue(r.Auth.Password) || isLiteralCredentialValue(r.Auth.Token) {
			logger.Warn("Registry has a literal credential in the runefile; consider moving it to a Secret and referencing it with fromSecret",
				log.Str("registry", r.Name))
		}
		// If direct fields provided in runefile, expand env and set
		if r.Auth.Username != "" {
			auth["username"] = os.ExpandEnv(r.Auth.Username)
		}
		if r.Auth.Password != "" {
			auth["password"] = os.ExpandEnv(r.Auth.Password)
		}
		if r.Auth.Token != "" {
			auth["token"] = os.ExpandEnv(r.Auth.Token)
		}

		// Set the type based on what fields are present
		if r.Auth.Type != "" {
			auth["type"] = r.Auth.Type
		} else if r.Auth.Username != "" && r.Auth.Password != "" {
			auth["type"] = "basic"
		} else if r.Auth.Token != "" {
			auth["type"] = "token"
		}

		// Set region if present
		if r.Auth.Region != "" {
			auth["region"] = r.Auth.Region
		}
	}
	return nil
}

// bootstrapRegistrySecret creates or updates a registry secret when bootstrap is requested
func bootstrapRegistrySecret(fromSecretNS, fromSecretName string, auth config.DockerRegistryAuth, secRepo *repos.SecretRepo, logger log.Logger) error {
	// prepare data map from env-expanded values
	data := map[string]string{}
	for k, val := range auth.Data {
		data[k] = os.ExpandEnv(val)
	}
	if len(data) == 0 {
		return nil
	}

	existing, err := secRepo.Get(context.Background(), fromSecretNS, fromSecretName)
	if errors.Is(err, repos.ErrUndecryptable) {
		// The secret exists but the current key cannot read it (it was written
		// under a different key). Re-seed it from config so the registry works
		// again — an overwrite, not a Create, which would fail as "exists".
		if auth.Immutable || auth.Manage == "ignore" {
			logger.Warn("Registry secret exists but cannot be read with the current master key; leaving it unchanged", log.Str("ref", fromSecretName))
			return nil
		}
		s := &types.Secret{Name: fromSecretName, Namespace: fromSecretNS, Data: data, Type: "static"}
		if uerr := secRepo.Update(context.Background(), fromSecretNS, fromSecretName, s); uerr != nil {
			logger.Error("Failed to re-seed unreadable registry secret", log.Str("ref", fromSecretName), log.Err(uerr))
			return uerr
		}
		logger.Info("Re-seeded registry secret that could not be read with the current master key", log.Str("ref", fromSecretName))
		return nil
	}
	if err != nil {
		// create
		s := &types.Secret{Name: fromSecretName, Namespace: fromSecretNS, Data: data, Type: "static"}
		if cerr := secRepo.Create(context.Background(), s); cerr != nil {
			logger.Error("Failed to create registry secret", log.Str("ref", fromSecretName), log.Err(cerr))
			return cerr
		}
		logger.Info("Created registry secret", log.Str("ref", fromSecretName))
	} else if !auth.Immutable {
		// update if different and manage != ignore
		if auth.Manage != "ignore" {
			// naive diff by JSON stringification via types; here just overwrite
			// Keep the owner: a runeset may own this secret, and dropping the
			// stamp would make its next cast see it as replaced.
			s := &types.Secret{Name: fromSecretName, Namespace: fromSecretNS, Data: data, Type: existing.Type,
				OwnedBy: existing.OwnedBy}
			if uerr := secRepo.Update(context.Background(), fromSecretNS, fromSecretName, s); uerr != nil {
				logger.Error("Failed to update registry secret", log.Str("ref", fromSecretName), log.Err(uerr))
				return uerr
			}
			logger.Info("Updated registry secret", log.Str("ref", fromSecretName))
		}
	}
	return nil
}

// errNoUsableCredential marks a secret that exists but carries no credential the
// puller recognises, as opposed to one that is missing. An ECR/GCP registry can
// still pull through the node's role in that case, so the caller keeps it.
var errNoUsableCredential = errors.New("registry secret carries no usable credential")

// resolveRegistrySecret fetches a registry secret and populates the auth map
// with the credentials it carries. It returns an error when the secret is
// missing or carries no usable credential, so the caller can skip that registry
// rather than feed the puller an entry it cannot authenticate with.
func resolveRegistrySecret(fromSecretNS, fromSecretName string, secRepo *repos.SecretRepo, logger log.Logger, auth map[string]any) error {
	s, err := secRepo.Get(context.Background(), fromSecretNS, fromSecretName)
	if errors.Is(err, repos.ErrUndecryptable) {
		// Unreadable under the current key: skip this registry's credentials
		// rather than fail the node. A pull from it may fail until the key that
		// wrote the secret is restored, or the secret is re-seeded.
		logger.Warn("Registry secret cannot be read with the current master key; starting without its credentials", log.Str("ref", fromSecretName))
		return nil
	}
	if err != nil {
		logger.Error("Failed to fetch registry secret", log.Str("ref", fromSecretName), log.Err(err))
		return err
	}
	fields, ok := registryauth.InferAuthFields(s.Data)
	if !ok {
		return fmt.Errorf("registry secret %q: %w", fromSecretName, errNoUsableCredential)
	}
	for k, v := range fields {
		auth[k] = v
	}
	return nil
}

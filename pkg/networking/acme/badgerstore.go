package acme

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// CertNamespace is the namespace used by BadgerCertStore. Built-in
// (seeded by SeedBuiltinNamespaces); operators see one Secret per
// host here when they `rune get secrets -n system`.
const CertNamespace = "system"

// certNamePrefix distinguishes ACME-issued certs from any other
// operator-managed Secrets in the system namespace.
const certNamePrefix = "acme-cert-"

// certDataCert / certDataKey are the data keys inside the Secret.
// Matches the well-known names a `tls.mode: manual` SecretName is
// expected to use, keeping the two stores shape-compatible.
const (
	certDataCert = "tls.crt"
	certDataKey  = "tls.key"
	// certDataRejected records why an issued cert was refused. It is not
	// read by anything that serves the cert.
	certDataRejected = "acme.rejected"
)

// BadgerCertStore persists ACME-issued certs through the existing
// SecretRepo (BadgerDB + the runed KEK encryption pipeline). One
// Secret per host under the `system` namespace.
//
// Wired in cmd/runed in place of MemCertStore so that runed restarts
// reuse the cert that's already on disk instead of re-issuing against
// the ACME provider — the production outage the Propeller team hit
// when our in-memory MemCertStore meant every restart counted as a
// fresh LE issuance against the per-identifier-set 168h rate limit.
type BadgerCertStore struct {
	repo *repos.SecretRepo
}

// NewBadgerCertStore returns a CertStore backed by the given store.
// The caller is responsible for ensuring the SecretRepo's KEK is
// already configured (same KEK as the rest of the runed store).
//
// SecretRepo's defaults reject zero-length key names, which would
// otherwise drop our tls.crt / tls.key writes on the floor. We
// inject our own limits at the cert-store layer so the operator's
// runefile [secret.limits] section can't accidentally shrink the
// envelope below what an ACME cert + key need to be persisted.
func NewBadgerCertStore(st store.Store, opts ...repos.SecretOption) *BadgerCertStore {
	merged := append([]repos.SecretOption{
		repos.WithSecretLimits(store.Limits{
			MaxKeyNameLength: 64,      // "tls.crt" / "tls.key" are 7
			MaxObjectBytes:   1 << 20, // 1 MiB — well above a PEM bundle + key
		}),
	}, opts...)
	return &BadgerCertStore{repo: repos.NewSecretRepo(st, merged...)}
}

// Set atomically writes cert + key for host. Idempotent — repeated
// Set calls for the same host overwrite the previous value (the
// SecretRepo bumps the internal version each time).
func (s *BadgerCertStore) Set(ctx context.Context, host string, cert, key []byte) error {
	if host == "" {
		return errors.New("acme: Set: empty host")
	}
	name := certNameFor(host)
	data := map[string]string{
		certDataCert: string(cert),
		certDataKey:  string(key),
	}

	existing, err := s.repo.Get(ctx, CertNamespace, name)
	switch {
	case err == nil && existing != nil:
		existing.Data = data
		return s.repo.Update(ctx, CertNamespace, name, existing)
	case errors.Is(err, repos.ErrUndecryptable):
		// The stored record can't be read with the current key, but a freshly
		// issued cert must still replace it wholesale — otherwise the host never
		// gets a usable cert and ACME is asked for one again and again. Update
		// reads only the stored version, not the data, so it replaces regardless.
		return s.repo.Update(ctx, CertNamespace, name, &types.Secret{
			Name:      name,
			Namespace: CertNamespace,
			Type:      "static",
			Data:      data,
		})
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("acme: load existing cert for %q: %w", host, err)
	}

	return s.repo.Create(ctx, &types.Secret{
		Name:      name,
		Namespace: CertNamespace,
		Type:      "static",
		Data:      data,
	})
}

// Reject records reason beside any cert stored for host, leaving the cert
// as it is.
func (s *BadgerCertStore) Reject(ctx context.Context, host, reason string) error {
	if host == "" {
		return errors.New("acme: Reject: empty host")
	}
	name := certNameFor(host)
	// The marker is added to the secret as it stands inside the update's
	// transaction, so a Set racing it is never overwritten. UpdateIf writes
	// next after check returns, so check fills it in.
	next := &types.Secret{Name: name, Namespace: CertNamespace}
	err := s.repo.UpdateIf(ctx, CertNamespace, name, next, func(cur *types.Secret) error {
		data := make(map[string]string, len(cur.Data)+1)
		for k, v := range cur.Data {
			data[k] = v
		}
		data[certDataRejected] = reason
		*next = *cur
		next.Data = data
		return nil
	})
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("acme: record refusal for %q: %w", host, err)
	}
	return s.repo.Create(ctx, &types.Secret{
		Name:      name,
		Namespace: CertNamespace,
		Type:      "static",
		Data:      map[string]string{certDataRejected: reason},
	})
}

// Rejection returns the reason Reject recorded for host, or "".
func (s *BadgerCertStore) Rejection(ctx context.Context, host string) (string, error) {
	sec, err := s.repo.Get(ctx, CertNamespace, certNameFor(host))
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("acme: load cert for %q: %w", host, err)
	}
	return sec.Data[certDataRejected], nil
}

// Get returns (nil, nil, nil) when no cert exists for host, and an error
// wrapping ErrEmptyCertRecord for a record missing its cert or key.
func (s *BadgerCertStore) Get(ctx context.Context, host string) ([]byte, []byte, error) {
	if host == "" {
		return nil, nil, errors.New("acme: Get: empty host")
	}
	sec, err := s.repo.Get(ctx, CertNamespace, certNameFor(host))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("acme: load cert for %q: %w", host, err)
	}
	cert := []byte(sec.Data[certDataCert])
	key := []byte(sec.Data[certDataKey])
	if len(cert) == 0 || len(key) == 0 {
		return nil, nil, fmt.Errorf("acme: cert for %q: %w", host, ErrEmptyCertRecord)
	}
	return cert, key, nil
}

// Delete removes the persisted cert for host. Idempotent on a
// missing host.
func (s *BadgerCertStore) Delete(ctx context.Context, host string) error {
	if host == "" {
		return errors.New("acme: Delete: empty host")
	}
	err := s.repo.Delete(ctx, CertNamespace, certNameFor(host))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// certNameFor returns the Secret name used to persist host's cert.
// SHA-256 hex of the lowercased host, prefixed for namespacing and
// debuggability when grepping the badger store. Output is always
// DNS-1123 valid: 11 ASCII characters of prefix plus 32 lowercase
// hex characters = 43, comfortably under the 63-char DNS label cap.
//
// Hashing trades reversibility (which Get/Set don't need) for
// guaranteed DNS-1123 compliance regardless of how exotic the host
// looks (wildcards, punycode, trailing dots, …). The host is
// preserved verbatim as a label on the Secret for operator debugging.
func certNameFor(host string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(host)))
	return certNamePrefix + hex.EncodeToString(sum[:16])
}

// NeedsRenewal reports whether certPEM should be renewed now,
// applied as (notAfter <= now + renewBefore). A parse failure is
// treated as "yes, renew" so a malformed persisted cert doesn't
// pin the orchestrator forever.
func NeedsRenewal(certPEM []byte, now time.Time, renewBefore time.Duration) bool {
	expiry, err := certNotAfter(certPEM)
	if err != nil {
		return true
	}
	return !expiry.After(now.Add(renewBefore))
}

package repos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

type SecretRepo struct {
	base *BaseRepo[types.Secret]

	// KEK management for secret repo
	kekOpts *crypto.KEKOptions
	kekOnce sync.Once
	kek     []byte
	kekErr  error

	// keyGate, when set, is the shared startup verdict on the master key; while
	// it reports blocked, reads and writes are refused so no caller writes a
	// secret under a key that cannot be trusted. Deletes do not consult it.
	keyGate *store.SecretKeyGate

	// secret limits
	secretLimits store.Limits
}

type SecretOption func(*SecretRepo)

func NewSecretRepo(core store.Store, opts ...SecretOption) *SecretRepo {
	repo := &SecretRepo{
		base: NewBaseRepo[types.Secret](core, types.ResourceTypeSecret),
	}

	o := core.GetOpts()
	repo.kekOpts = o.KEKOptions
	repo.secretLimits = o.SecretLimits
	repo.kek = o.KEKBytes
	repo.keyGate = o.KEKGate

	for _, opt := range opts {
		opt(repo)
	}
	return repo
}

// keyBlocked returns ErrKeyUnusable (wrapping the operator-facing reason) when
// the startup gate has judged the master key unusable, else nil. Reads and
// writes call it first; deletes do not, so a lost key can always be cleared.
func (r *SecretRepo) keyBlocked() error {
	if reason := r.keyGate.Blocked(); reason != "" {
		return fmt.Errorf("%w: %s", ErrKeyUnusable, reason)
	}
	return nil
}

// KeyBlockedReason returns the operator-facing reason the master key is unusable,
// or "" when it is usable. A caller about to delete secrets uses it to refuse
// before anything is removed, rather than stop half-way: deletes don't consult
// the gate (a lost key can always be cleared), so a destructive op spanning
// secrets must check this itself.
func (r *SecretRepo) KeyBlockedReason() string {
	return r.keyGate.Blocked()
}

func WithSecretLimits(limits store.Limits) SecretOption {
	return func(r *SecretRepo) {
		r.secretLimits = limits
	}
}

func WithKEKOptions(opts *crypto.KEKOptions) SecretOption {
	return func(r *SecretRepo) {
		r.kekOpts = opts
	}
}

func WithKEKBytes(key []byte) SecretOption {
	return func(r *SecretRepo) {
		r.kek = append([]byte(nil), key...)
	}
}

// WithKEKGate sets the shared master-key gate, overriding whatever the store
// carries. Used at wiring points that build a repo before the store's gate is
// in place, and by tests that exercise the refusal directly.
func WithKEKGate(gate *store.SecretKeyGate) SecretOption {
	return func(r *SecretRepo) {
		r.keyGate = gate
	}
}

// Create using fields on secret (no ref required)
func (r *SecretRepo) Create(ctx context.Context, s *types.Secret) error {
	if err := r.keyBlocked(); err != nil {
		return err
	}
	if s == nil || s.Name == "" || s.Namespace == "" {
		return fmt.Errorf("invalid secret")
	}
	if err := utils.ValidateDNS1123Name(s.Name); err != nil {
		return fmt.Errorf("secret name validation failed: %w", err)
	}

	if err := r.validateSecretData(s.Data); err != nil {
		return err
	}

	if s.ID == "" {
		s.ID = uuid.NewString()
	}

	now := time.Now()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	rec, err := r.encryptSecret(*s, 1)
	if err != nil {
		return err
	}
	return r.base.core.Create(ctx, types.ResourceTypeSecret, s.Namespace, s.Name, rec)
}

func (r *SecretRepo) CreateRef(ctx context.Context, ref string, s *types.Secret) error {
	pr, err := types.ParseResourceRef(ref)
	if err != nil {
		return err
	}
	if s != nil {
		if s.Namespace == "" {
			s.Namespace = pr.Namespace
		}
		if s.Name == "" {
			s.Name = pr.Name
		}
	}
	return r.Create(ctx, s)
}

func (r *SecretRepo) Get(ctx context.Context, namespace, name string) (*types.Secret, error) {
	// Look the record up before the key gate: a name that isn't there must report
	// NotFound even while the key is blocked, so deleting a non-existent secret
	// isn't met with "can't read it" for a record that never existed. Reading the
	// stored row is only its ciphertext; the gate still guards decryption below,
	// so no secret data is read under an untrusted key.
	var stored types.StoredSecret
	if err := r.base.core.Get(ctx, types.ResourceTypeSecret, namespace, name, &stored); err != nil {
		return nil, err
	}
	if err := r.keyBlocked(); err != nil {
		return nil, err
	}
	return r.decryptSecret(stored)
}

// GetOwner returns the stored secret's ownership metadata without decrypting it
// and without the key gate. Release planning uses it to check ownership before
// replacing or deleting a record, so a cast or uninstall still works when the
// record was written under a different key, or the key is missing entirely —
// cases a decrypting Get would turn into an error and strand. found is false
// when no record exists.
func (r *SecretRepo) GetOwner(ctx context.Context, namespace, name string) (owner *types.OwnedBy, found bool, err error) {
	var stored types.StoredSecret
	if err := r.base.core.Get(ctx, types.ResourceTypeSecret, namespace, name, &stored); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return stored.OwnedBy, true, nil
}

func (r *SecretRepo) Update(ctx context.Context, namespace, name string, s *types.Secret, opts ...store.UpdateOption) error {
	if err := r.keyBlocked(); err != nil {
		return err
	}
	// Read the stored record for its version and creation time only — no
	// decrypt — so that with a usable key a secret that the key cannot read
	// (one written under a different key) can still be replaced wholesale.
	var stored types.StoredSecret
	if err := r.base.core.Get(ctx, types.ResourceTypeSecret, namespace, name, &stored); err != nil {
		return err
	}
	next := stored.Version + 1
	if err := utils.ValidateDNS1123Name(s.Name); err != nil {
		return fmt.Errorf("secret name validation failed: %w", err)
	}
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	if err := r.validateSecretData(s.Data); err != nil {
		return err
	}
	// Keep the stored owner when the caller doesn't set one — owner lives in
	// plaintext metadata, so this holds even for a record the key can't read,
	// letting a usable key replace an unreadable secret without losing its owner.
	if s.OwnedBy == nil {
		s.OwnedBy = stored.OwnedBy
	}
	s.CreatedAt = stored.CreatedAt
	s.UpdatedAt = time.Now()
	rec, err := r.encryptSecret(*s, next)
	if err != nil {
		return err
	}
	return r.base.core.Update(ctx, types.ResourceTypeSecret, namespace, name, rec, opts...)
}

// UpdateIf is Update with a precondition on the current secret, checked
// inside the write's transaction: if the secret changes between the check and
// the write, the transaction retries on the fresh record. check sees it
// decrypted, and a check error aborts the write. If the stored record can't be
// decrypted with the usable key, UpdateIf aborts with ErrUndecryptable — it
// never hands check a data-less secret, so a check that reads the data can't be
// fooled into writing back a record that drops it. Owner-only callers that want
// to replace an unreadable record use UpdateIfOwner.
func (r *SecretRepo) UpdateIf(ctx context.Context, namespace, name string, s *types.Secret, check func(current *types.Secret) error, opts ...store.UpdateOption) error {
	return r.updateIf(ctx, namespace, name, s, check, false, opts...)
}

// UpdateIfOwner is UpdateIf for callers whose check reads ONLY the plaintext
// owner. When the stored record can't be decrypted (written under a different
// key, though the current key is usable), it runs check against metadata — real
// name/owner/version, no data — so an owner can replace a record this key can't
// read instead of being stranded. The caller must not read cur.Data: it is
// empty and cur.Unreadable is set.
func (r *SecretRepo) UpdateIfOwner(ctx context.Context, namespace, name string, s *types.Secret, check func(current *types.Secret) error, opts ...store.UpdateOption) error {
	return r.updateIf(ctx, namespace, name, s, check, true, opts...)
}

func (r *SecretRepo) updateIf(ctx context.Context, namespace, name string, s *types.Secret, check func(current *types.Secret) error, tolerateUnreadable bool, opts ...store.UpdateOption) error {
	if err := r.keyBlocked(); err != nil {
		return err
	}
	if err := utils.ValidateDNS1123Name(s.Name); err != nil {
		return fmt.Errorf("secret name validation failed: %w", err)
	}
	if s.ID == "" {
		s.ID = uuid.NewString()
	}
	if err := r.validateSecretData(s.Data); err != nil {
		return err
	}
	var stored types.StoredSecret
	entered := false
	err := r.base.core.UpdateFunc(ctx, types.ResourceTypeSecret, namespace, name, &stored, func() error {
		entered = true
		cur, err := r.decryptSecret(stored)
		if err != nil {
			if !errors.Is(err, ErrUndecryptable) || !tolerateUnreadable {
				return err
			}
			// The usable key (the gate above didn't refuse) can't read this one
			// record — it was written under a different key — but the owner is
			// plaintext metadata, so an owner-only check still runs and the owner
			// can replace it wholesale instead of being stranded.
			cur = storedSecretMetadata(stored)
		}
		if err := check(cur); err != nil {
			return err
		}
		next := *s
		next.CreatedAt = stored.CreatedAt
		next.UpdatedAt = time.Now()
		rec, err := r.encryptSecret(next, stored.Version+1)
		if err != nil {
			return err
		}
		stored = rec
		return nil
	}, opts...)
	if err != nil && !entered && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

func (r *SecretRepo) Delete(ctx context.Context, namespace, name string) error {
	return r.base.core.Delete(ctx, types.ResourceTypeSecret, namespace, name)
}

// DeleteIf deletes the secret only if check accepts it as stored, checked
// inside the delete's transaction; a check error aborts the delete. If the
// stored record can't be decrypted it aborts with ErrUndecryptable; owner-only
// callers that want to delete an unreadable record use DeleteIfOwner.
func (r *SecretRepo) DeleteIf(ctx context.Context, namespace, name string, check func(current *types.Secret) error) error {
	return r.deleteIf(ctx, namespace, name, check, false)
}

// DeleteIfOwner is DeleteIf for callers whose check reads ONLY the plaintext
// owner. A record this key can't read is still deletable off its metadata owner
// rather than stranded with no way to remove it. The caller must not read
// cur.Data: it is empty and cur.Unreadable is set.
func (r *SecretRepo) DeleteIfOwner(ctx context.Context, namespace, name string, check func(current *types.Secret) error) error {
	return r.deleteIf(ctx, namespace, name, check, true)
}

func (r *SecretRepo) deleteIf(ctx context.Context, namespace, name string, check func(current *types.Secret) error, tolerateUnreadable bool) error {
	var stored types.StoredSecret
	var checkErr error
	err := r.base.core.DeleteFunc(ctx, types.ResourceTypeSecret, namespace, name, &stored, func() error {
		cur, err := r.decryptSecret(stored)
		if err != nil {
			if !errors.Is(err, ErrUndecryptable) || !tolerateUnreadable {
				checkErr = err
				return err
			}
			cur = storedSecretMetadata(stored)
		}
		checkErr = check(cur)
		return checkErr
	})
	if err != nil && checkErr == nil && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

// ListVersions returns every historical version of a secret, decrypted, in
// descending Version order. Useful for `rune secret versions`.
//
// The underlying store keeps every Update as a distinct version row so this
// includes plaintext data for each one — callers must therefore gate access
// behind the secrets:reveal verb if they expose Data downstream.
func (r *SecretRepo) ListVersions(ctx context.Context, namespace, name string) ([]*types.Secret, error) {
	if err := r.keyBlocked(); err != nil {
		return nil, err
	}
	hist, err := r.base.core.GetHistory(ctx, types.ResourceTypeSecret, namespace, name)
	if err != nil {
		return nil, err
	}
	out := make([]*types.Secret, 0, len(hist))
	for _, h := range hist {
		stored, err := historyToStored(h.Resource)
		if err != nil {
			return nil, err
		}
		s, err := r.decryptSecret(stored)
		if err != nil {
			if !errors.Is(err, ErrUndecryptable) {
				return nil, err
			}
			// An older version written under a different key stays listable by
			// its metadata (no data) — so `secret versions` still works after a
			// usable key replaces a secret that this key couldn't read.
			s = storedSecretMetadata(stored)
		}
		out = append(out, s)
	}
	// hist order from the store is newest-first by storage timestamp; ensure
	// strict descending Version ordering for stable callers.
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Version > out[i].Version {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out, nil
}

// GetVersionN returns a specific historical version of a secret. The version
// numbers are the monotonically-increasing user-facing integers carried on
// types.Secret.Version, NOT the opaque store version IDs.
//
// The target version is decrypted strictly: unlike ListVersions, which
// tolerates an unreadable version so `secret versions` can still list it by
// metadata, a caller that fetches one version wants its data. Rollback and
// reveal-version both build on this, so an unreadable target returns
// ErrUndecryptable rather than an empty secret — a rollback onto empty data
// would silently wipe the secret's current value.
func (r *SecretRepo) GetVersionN(ctx context.Context, namespace, name string, version int) (*types.Secret, error) {
	if err := r.keyBlocked(); err != nil {
		return nil, err
	}
	hist, err := r.base.core.GetHistory(ctx, types.ResourceTypeSecret, namespace, name)
	if err != nil {
		return nil, err
	}
	for _, h := range hist {
		stored, err := historyToStored(h.Resource)
		if err != nil {
			return nil, err
		}
		if stored.Version == version {
			return r.decryptSecret(stored)
		}
	}
	return nil, fmt.Errorf("version %d of secret %s/%s %w", version, namespace, name, store.ErrNotFound)
}

// Rollback rewrites the secret to the contents of a prior version, producing
// a NEW version (head+1). The old versions are retained in history. Returns
// the freshly-written secret on success.
func (r *SecretRepo) Rollback(ctx context.Context, namespace, name string, toVersion int, opts ...store.UpdateOption) (*types.Secret, error) {
	if err := r.keyBlocked(); err != nil {
		return nil, err
	}
	prior, err := r.GetVersionN(ctx, namespace, name, toVersion)
	if err != nil {
		return nil, err
	}
	cur, err := r.Get(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	// A rollback restores data, not ownership: the release that owns the
	// secret still owns it.
	desired := &types.Secret{
		Name:      name,
		Namespace: namespace,
		Type:      prior.Type,
		Data:      prior.Data,
		OwnedBy:   cur.OwnedBy,
	}
	if err := r.Update(ctx, namespace, name, desired, opts...); err != nil {
		return nil, err
	}
	return r.Get(ctx, namespace, name)
}

// historyToStored re-marshals an interface{} returned by Store.GetHistory
// into a StoredSecret. The store layer goes through json.Unmarshal into
// interface{}, leaving us with a map[string]interface{}; round-tripping back
// through json is the simplest way to recover the typed shape.
func historyToStored(raw interface{}) (types.StoredSecret, error) {
	switch v := raw.(type) {
	case types.StoredSecret:
		return v, nil
	case *types.StoredSecret:
		if v == nil {
			return types.StoredSecret{}, fmt.Errorf("nil stored secret in history")
		}
		return *v, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return types.StoredSecret{}, fmt.Errorf("re-marshal history entry: %w", err)
	}
	var stored types.StoredSecret
	if err := json.Unmarshal(b, &stored); err != nil {
		return types.StoredSecret{}, fmt.Errorf("decode history entry: %w", err)
	}
	return stored, nil
}

// PartialDecryptError reports that some stored records in a List could not be
// returned with their data. It keeps two causes apart because they need
// opposite remedies: Undecryptable records parsed but this key couldn't open
// them (typically written under a different key — restore that key), while
// Damaged records wouldn't deserialize at all (corrupt — restore from backup or
// remove them; not a key problem). List returns the readable secrets, plus a
// metadata-only entry for each undecryptable one, alongside this error, so one
// bad record doesn't hide the rest. Callers surface the names and continue.
type PartialDecryptError struct {
	// Undecryptable holds the "namespace/name" of each record this key couldn't
	// decrypt.
	Undecryptable []string
	// Damaged holds a best-effort label for each record that wouldn't parse.
	Damaged []string
}

func (e *PartialDecryptError) Error() string {
	return fmt.Sprintf("%d undecryptable and %d damaged secret record(s): undecryptable=%v damaged=%v",
		len(e.Undecryptable), len(e.Damaged), e.Undecryptable, e.Damaged)
}

func (r *SecretRepo) List(ctx context.Context, namespace string) ([]*types.Secret, error) {
	// A blocked key must not hide the namespace: list every secret by its
	// plaintext metadata so the operator can still see and delete them, and
	// return the blocked reason alongside. Reads of the data itself stay refused
	// (Get/Reveal), so nothing is read under an untrusted key.
	blocked := r.keyBlocked()

	// Read raw records and deserialize one at a time: a single record with a
	// damaged field would fail a typed list of the whole namespace, hiding every
	// other secret. A record that won't deserialize is skipped and named, the
	// same as a nameless one, so one bad row doesn't take down `get secrets`.
	var rawList []json.RawMessage
	if err := r.base.core.List(ctx, types.ResourceTypeSecret, namespace, &rawList); err != nil {
		return nil, err
	}
	out := make([]*types.Secret, 0, len(rawList))
	var undecryptable, damaged []string
	for _, raw := range rawList {
		var rec types.StoredSecret
		if derr := json.Unmarshal(raw, &rec); derr != nil {
			// Won't parse at all: corrupt, not a key problem. Detectable even
			// while blocked, since it needs no decrypt.
			damaged = append(damaged, rawSecretLabel(raw))
			continue
		}
		// A record with no name can't be addressed by a later get or delete, so
		// skip it rather than emit a nameless entry; name it among the damaged.
		if rec.Name == "" {
			damaged = append(damaged, rec.Namespace+"/<malformed record>")
			continue
		}
		if blocked != nil {
			out = append(out, storedSecretMetadata(rec))
			continue
		}
		s, err := r.decryptSecret(rec)
		if err != nil {
			// Keep the secret visible by name (metadata is plaintext) rather
			// than failing the whole list; the caller names the failures.
			undecryptable = append(undecryptable, rec.Namespace+"/"+rec.Name)
			out = append(out, storedSecretMetadata(rec))
			continue
		}
		out = append(out, s)
	}
	// Damaged records are found whether or not the key is usable, so surface them
	// even while blocked (joined so the caller still sees ErrKeyUnusable too)
	// rather than dropping them.
	if blocked != nil {
		if len(damaged) > 0 {
			return out, errors.Join(blocked, &PartialDecryptError{Damaged: damaged})
		}
		return out, blocked
	}
	if len(undecryptable) > 0 || len(damaged) > 0 {
		return out, &PartialDecryptError{Undecryptable: undecryptable, Damaged: damaged}
	}
	return out, nil
}

// ProbeDecryptable reports how the repo's current key fares against every stored
// secret in every namespace: readable is the count it decrypts; unreadable names
// ("namespace/name") the records that parse but this key can't open; damaged
// names the records that don't deserialize at all (a bad field type); total is
// how many were seen. It drives the startup decision to treat a key as usable
// (it opens at least one) or wrong (it opens none). Keeping damaged apart from
// unreadable lets the caller tell "wrong key" from "corrupt records", which need
// opposite remedies. It ignores the key gate — it is what the verdict is built
// from. Reading one record at a time means one damaged row doesn't fail the probe.
func (r *SecretRepo) ProbeDecryptable(ctx context.Context) (readable int, unreadable, damaged []string, total int, err error) {
	var rawList []json.RawMessage
	if err := r.base.core.ListAll(ctx, types.ResourceTypeSecret, &rawList); err != nil {
		return 0, nil, nil, 0, err
	}
	for _, raw := range rawList {
		var rec types.StoredSecret
		if derr := json.Unmarshal(raw, &rec); derr != nil {
			damaged = append(damaged, rawSecretLabel(raw))
			continue
		}
		if _, derr := r.decryptSecret(rec); derr != nil {
			unreadable = append(unreadable, rec.Namespace+"/"+rec.Name)
			continue
		}
		readable++
	}
	return readable, unreadable, damaged, len(rawList), nil
}

// rawSecretLabel extracts a best-effort "namespace/name" from a stored record
// that did not deserialize as a StoredSecret, for logging and listing. A record
// whose own name or namespace field is the damaged one yields a placeholder.
func rawSecretLabel(raw json.RawMessage) string {
	var id struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	}
	if err := json.Unmarshal(raw, &id); err != nil || (id.Namespace == "" && id.Name == "") {
		return "<unidentified damaged record>"
	}
	return id.Namespace + "/" + id.Name
}

// storedSecretMetadata builds a Secret from the plaintext fields of a stored
// record, with no Data, for a record that could not be decrypted.
func storedSecretMetadata(rec types.StoredSecret) *types.Secret {
	return &types.Secret{
		Name:       rec.Name,
		Namespace:  rec.Namespace,
		Version:    rec.Version,
		CreatedAt:  rec.CreatedAt,
		UpdatedAt:  rec.UpdatedAt,
		Type:       "static",
		OwnedBy:    rec.OwnedBy,
		Unreadable: true,
	}
}

func (r *SecretRepo) encryptSecret(s types.Secret, version int) (types.StoredSecret, error) {
	// A metadata-only placeholder (a record this key couldn't decrypt) carries
	// no data; re-encrypting it would replace the real ciphertext with empty
	// values. Refuse it here so no write path — a mishandled pre-image, a
	// copy/adopt/rotation that read then wrote — can quietly wipe a secret.
	if s.Unreadable {
		return types.StoredSecret{}, ErrUnreadableWriteback
	}
	pt, err := json.Marshal(s.Data)
	if err != nil {
		return types.StoredSecret{}, err
	}
	dek, err := crypto.RandomBytes(32)
	if err != nil {
		return types.StoredSecret{}, err
	}
	aead, err := crypto.NewAEADCipher(dek)
	if err != nil {
		return types.StoredSecret{}, err
	}
	ad := []byte(fmt.Sprintf("%s|%s|%d", s.Namespace, s.Name, version))
	ct, err := aead.Encrypt(pt, ad)
	if err != nil {
		return types.StoredSecret{}, err
	}
	kek, err := r.ensureKEK()
	if err != nil {
		return types.StoredSecret{}, err
	}
	kekAEAD, err := crypto.NewAEADCipher(kek)
	if err != nil {
		return types.StoredSecret{}, err
	}
	wrapped, err := kekAEAD.Encrypt(dek, []byte(fmt.Sprintf("%s|%s|%d|dek", s.Namespace, s.Name, version)))
	if err != nil {
		return types.StoredSecret{}, err
	}
	return types.StoredSecret{
		Name:       s.Name,
		Namespace:  s.Namespace,
		Version:    version,
		CreatedAt:  s.CreatedAt,
		UpdatedAt:  s.UpdatedAt,
		Ciphertext: ct,
		WrappedDEK: wrapped,
		OwnedBy:    s.OwnedBy,
	}, nil
}

func (r *SecretRepo) decryptSecret(rec types.StoredSecret) (*types.Secret, error) {
	kek, err := r.ensureKEK()
	if err != nil {
		return nil, err
	}
	kekAEAD, err := crypto.NewAEADCipher(kek)
	if err != nil {
		return nil, err
	}
	dek, err := kekAEAD.Decrypt(rec.WrappedDEK, []byte(fmt.Sprintf("%s|%s|%d|dek", rec.Namespace, rec.Name, rec.Version)))
	if err != nil {
		// The DEK is wrapped under the master key; a failure here is the wrong
		// master key, not a corrupt record, so mark it undecryptable.
		return nil, fmt.Errorf("%w: %s/%s", ErrUndecryptable, rec.Namespace, rec.Name)
	}
	aead, err := crypto.NewAEADCipher(dek)
	if err != nil {
		return nil, err
	}
	pt, err := aead.Decrypt(rec.Ciphertext, []byte(fmt.Sprintf("%s|%s|%d", rec.Namespace, rec.Name, rec.Version)))
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s", ErrUndecryptable, rec.Namespace, rec.Name)
	}
	var data map[string]string
	if err := json.Unmarshal(pt, &data); err != nil {
		return nil, err
	}
	return &types.Secret{
		Name:      rec.Name,
		Namespace: rec.Namespace,
		Version:   rec.Version,
		Data:      data,
		CreatedAt: rec.CreatedAt,
		UpdatedAt: rec.UpdatedAt,
		Type:      "static",
		OwnedBy:   rec.OwnedBy,
	}, nil
}

// ensureKEK returns the repo's master key, loading it from the configured
// source once if it was not injected. It never generates a key: runed decides
// and generates the key at startup and hands it to every repo (WithKEKBytes /
// the store's KEKBytes), so a repo reaching here with a missing key fails closed
// rather than minting a fresh one that would strand the stored secrets.
func (r *SecretRepo) ensureKEK() ([]byte, error) {
	r.kekOnce.Do(func() {
		if len(r.kek) == 32 {
			// already injected via WithKEKBytes / the store's KEKBytes
			return
		}
		if r.kekOpts == nil {
			r.kekErr = fmt.Errorf("KEK options not configured in BaseRepo; use WithKEKOptions or WithKEKBytes")
			return
		}
		r.kek, r.kekErr = crypto.LoadKEK(*r.kekOpts)
	})
	return r.kek, r.kekErr
}

func (r *SecretRepo) validateSecretData(data map[string]string) error {
	var total int
	for k, v := range data {
		if len(k) > r.secretLimits.MaxKeyNameLength {
			return fmt.Errorf("secret key name too long: %s", k)
		}
		total += len(v)
		if total > r.secretLimits.MaxObjectBytes {
			return fmt.Errorf("secret data exceeds 1MiB limit")
		}
	}
	return nil
}

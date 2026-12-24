package repos

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

func keyOf(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

func repoWith(st store.Store, key []byte, gate *store.SecretKeyGate) *SecretRepo {
	return NewSecretRepo(st,
		WithKEKBytes(key),
		WithKEKGate(gate),
		WithSecretLimits(store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}),
	)
}

func mustCreate(t *testing.T, r *SecretRepo, ns, name string) {
	t.Helper()
	if err := r.Create(context.Background(), &types.Secret{
		Name: name, Namespace: ns, Data: map[string]string{"k": "v"},
	}); err != nil {
		t.Fatalf("create %s/%s: %v", ns, name, err)
	}
}

// ProbeDecryptable is what the startup verdict is built from: it must count the
// secrets the current key opens, name the rest, and never adopt or record.
func TestProbeDecryptable_OpensNoneSomeAll(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)

	a := repoWith(st, keyA, nil)
	mustCreate(t, a, "default", "one")
	mustCreate(t, a, "default", "two")

	// keyA opens both.
	if r, u, d, total, err := a.ProbeDecryptable(ctx); err != nil || r != 2 || len(u) != 0 || len(d) != 0 || total != 2 {
		t.Fatalf("keyA probe = (r=%d u=%v d=%v total=%d err=%v), want (2, [], [], 2, nil)", r, u, d, total, err)
	}
	// keyB opens none of them.
	b := repoWith(st, keyB, nil)
	if r, u, d, total, err := b.ProbeDecryptable(ctx); err != nil || r != 0 || len(u) != 2 || len(d) != 0 || total != 2 {
		t.Fatalf("keyB probe = (r=%d u=%v d=%v total=%d err=%v), want (0, 2 names, [], 2, nil)", r, u, d, total, err)
	}
	// A split store: add one under keyB, so keyA opens 2 of 3, keyB opens 1 of 3.
	mustCreate(t, b, "default", "three")
	if r, _, _, total, _ := a.ProbeDecryptable(ctx); r != 2 || total != 3 {
		t.Fatalf("keyA split probe = (r=%d total=%d), want (2, 3)", r, total)
	}
	if r, _, _, total, _ := b.ProbeDecryptable(ctx); r != 1 || total != 3 {
		t.Fatalf("keyB split probe = (r=%d total=%d), want (1, 3)", r, total)
	}
}

// An unusable gate refuses every read and write, whatever the key bytes, so no
// subsystem can write a secret under a key that cannot be trusted. Delete is
// always allowed, since it needs no key.
func TestKeyGate_RefusesReadsAndWrites_AllowsDelete(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	key := keyOf(0xA)

	// Seed a secret with the gate open, then close it.
	seed := repoWith(st, key, nil)
	mustCreate(t, seed, "default", "s")

	gate := &store.SecretKeyGate{}
	gate.Set(false, "the secret master key in file /x cannot decrypt any stored secret")
	r := repoWith(st, key, gate)

	assertBlocked := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrKeyUnusable) {
			t.Fatalf("%s: err = %v, want ErrKeyUnusable", name, err)
		}
	}
	assertBlocked("Create", r.Create(ctx, &types.Secret{Name: "n", Namespace: "default", Data: map[string]string{"k": "v"}}))
	_, err := r.Get(ctx, "default", "s")
	assertBlocked("Get", err)
	assertBlocked("Update", r.Update(ctx, "default", "s", &types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"k": "v2"}}))
	_, err = r.List(ctx, "default")
	assertBlocked("List", err)
	_, err = r.ListVersions(ctx, "default", "s")
	assertBlocked("ListVersions", err)
	_, err = r.Rollback(ctx, "default", "s", 1)
	assertBlocked("Rollback", err)

	// Delete must still work with the gate closed.
	if err := r.Delete(ctx, "default", "s"); err != nil {
		t.Fatalf("Delete with closed gate: %v, want nil", err)
	}
}

// List surfaces one unreadable secret by name (metadata only) rather than
// failing the whole namespace.
func TestList_PartialDecrypt(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)

	a := repoWith(st, keyA, nil)
	mustCreate(t, a, "default", "readable")
	repoWith(st, keyB, nil).Create(ctx, &types.Secret{Name: "stranded", Namespace: "default", Data: map[string]string{"k": "v"}})

	out, err := a.List(ctx, "default")
	var partial *PartialDecryptError
	if !errors.As(err, &partial) {
		t.Fatalf("List err = %v, want PartialDecryptError", err)
	}
	if len(partial.Undecryptable) != 1 || partial.Undecryptable[0] != "default/stranded" {
		t.Fatalf("partial undecryptable = %v, want [default/stranded]", partial.Undecryptable)
	}
	if len(partial.Damaged) != 0 {
		t.Fatalf("no record is damaged here, got %v", partial.Damaged)
	}
	if len(out) != 2 {
		t.Fatalf("List returned %d entries, want 2 (readable + metadata)", len(out))
	}
	for _, s := range out {
		if s.Name == "stranded" && len(s.Data) != 0 {
			t.Fatalf("unreadable entry should carry no Data, got %v", s.Data)
		}
	}
}

// A blocked key must still list secrets by name (metadata only), so an
// operator can see what is there and delete it — the way back from a store
// that has locked itself. The data stays hidden and the reason is returned.
func TestList_Blocked_ListsNamesForOperator(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	key := keyOf(0xA)
	seed := repoWith(st, key, nil)
	mustCreate(t, seed, "default", "one")
	mustCreate(t, seed, "default", "two")

	gate := &store.SecretKeyGate{}
	gate.Set(false, "the secret master key is not present")
	out, err := repoWith(st, key, gate).List(ctx, "default")
	if !errors.Is(err, ErrKeyUnusable) {
		t.Fatalf("blocked List err = %v, want ErrKeyUnusable (reason surfaced)", err)
	}
	if len(out) != 2 {
		t.Fatalf("blocked List returned %d entries, want 2 names so the operator can see and delete", len(out))
	}
	for _, s := range out {
		if s.Name == "" {
			t.Fatal("blocked List entry is missing its name")
		}
		if len(s.Data) != 0 {
			t.Fatalf("blocked List must not expose data, got %v", s.Data)
		}
	}
}

// UpdateIfOwner can replace a record the usable key can't read: the ownership
// check runs off the plaintext owner metadata (cur.Unreadable set, no data), so
// an owner is not stranded by one secret written under a different key. Plain
// UpdateIf, whose check may read the data, aborts instead.
func TestUpdateIfOwner_ReplacesUnreadable_CheckSeesOwner(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)
	owner := &types.OwnedBy{Release: "demo", Revision: 1, Manager: types.ManagerRuneset}
	if err := repoWith(st, keyA, nil).Create(ctx, &types.Secret{
		Name: "s", Namespace: "default", Data: map[string]string{"old": "1"}, OwnedBy: owner,
	}); err != nil {
		t.Fatalf("seed under keyA: %v", err)
	}

	open := &store.SecretKeyGate{}
	open.Set(true, "")
	b := repoWith(st, keyB, open)

	// Plain UpdateIf must abort rather than hand a data-reading check empty data.
	strictErr := b.UpdateIf(ctx, "default", "s",
		&types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"new": "2"}, OwnedBy: owner},
		func(cur *types.Secret) error { return nil })
	if !errors.Is(strictErr, ErrUndecryptable) {
		t.Fatalf("UpdateIf on an unreadable secret = %v, want ErrUndecryptable", strictErr)
	}

	sawOwner, sawUnreadable := "", false
	err := b.UpdateIfOwner(ctx, "default", "s",
		&types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"new": "2"}, OwnedBy: owner},
		func(cur *types.Secret) error {
			if cur.OwnedBy != nil {
				sawOwner = cur.OwnedBy.Release
			}
			sawUnreadable = cur.Unreadable
			return nil
		})
	if err != nil {
		t.Fatalf("UpdateIfOwner replacing an unreadable secret: %v", err)
	}
	if sawOwner != "demo" || !sawUnreadable {
		t.Fatalf("check saw owner %q unreadable=%v, want demo + unreadable", sawOwner, sawUnreadable)
	}
	if got, _ := b.Get(ctx, "default", "s"); got == nil || got.Data["new"] != "2" {
		t.Fatalf("data after UpdateIfOwner = %+v, want new:2", got)
	}
}

// DeleteIfOwner can delete a record the key can't read: the ownership check runs
// off the plaintext owner, so an undecryptable secret is never stranded with no
// way to remove it. Plain DeleteIf aborts instead.
func TestDeleteIfOwner_DeletesUnreadable_CheckSeesOwner(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)
	owner := &types.OwnedBy{Release: "demo", Revision: 1, Manager: types.ManagerRuneset}
	seed := func() {
		if err := repoWith(st, keyA, nil).Create(ctx, &types.Secret{
			Name: "s", Namespace: "default", Data: map[string]string{"k": "v"}, OwnedBy: owner,
		}); err != nil {
			t.Fatalf("seed under keyA: %v", err)
		}
	}
	seed()

	// Plain DeleteIf must abort on an unreadable record.
	if err := repoWith(st, keyB, nil).DeleteIf(ctx, "default", "s", func(cur *types.Secret) error {
		return nil
	}); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("DeleteIf on an unreadable secret = %v, want ErrUndecryptable", err)
	}

	sawOwner := ""
	err := repoWith(st, keyB, nil).DeleteIfOwner(ctx, "default", "s", func(cur *types.Secret) error {
		if cur.OwnedBy != nil {
			sawOwner = cur.OwnedBy.Release
		}
		return nil
	})
	if err != nil {
		t.Fatalf("DeleteIfOwner on an unreadable secret: %v", err)
	}
	if sawOwner != "demo" {
		t.Fatalf("check saw owner %q, want demo", sawOwner)
	}
	if _, gerr := repoWith(st, keyA, nil).Get(ctx, "default", "s"); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("secret should be gone, get = %v", gerr)
	}
}

// GetVersionN decrypts its target strictly: an unreadable version is an error,
// not an empty secret — so Rollback onto it aborts instead of silently wiping
// the current value, and reveal-version surfaces the error.
func TestGetVersionN_UndecryptableTarget_ErrorsAndRollbackDoesNotWipe(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)
	if err := repoWith(st, keyA, nil).Create(ctx, &types.Secret{
		Name: "s", Namespace: "default", Data: map[string]string{"v": "1"},
	}); err != nil {
		t.Fatalf("seed v1 under keyA: %v", err)
	}
	open := &store.SecretKeyGate{}
	open.Set(true, "")
	b := repoWith(st, keyB, open)
	if err := b.Update(ctx, "default", "s", &types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"v": "2"}}); err != nil {
		t.Fatalf("replace v2 under keyB: %v", err)
	}

	if _, err := b.GetVersionN(ctx, "default", "s", 1); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("GetVersionN of the undecryptable v1 = %v, want ErrUndecryptable", err)
	}
	if _, err := b.Rollback(ctx, "default", "s", 1); !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("Rollback onto the undecryptable v1 = %v, want ErrUndecryptable", err)
	}
	// The current value must survive the aborted rollback.
	if got, _ := b.Get(ctx, "default", "s"); got == nil || got.Data["v"] != "2" {
		t.Fatalf("current value after aborted rollback = %+v, want v:2 intact", got)
	}
}

// The repo refuses to write back a metadata-only placeholder, so no path that
// read an unreadable record can re-encrypt it into empty data.
func TestWriteBack_MetadataOnly_Refused(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	b := repoWith(st, keyOf(0xA), nil)
	meta := &types.Secret{Name: "s", Namespace: "default", Unreadable: true, OwnedBy: &types.OwnedBy{Release: "demo"}}
	if err := b.Create(ctx, meta); !errors.Is(err, ErrUnreadableWriteback) {
		t.Fatalf("Create of a metadata-only secret = %v, want ErrUnreadableWriteback", err)
	}
}

// After a usable key replaces a secret written under a different key, the older
// version is still undecryptable; `secret versions` must list it by metadata
// rather than failing the whole call.
func TestListVersions_UndecryptableOldVersion_ListedByMetadata(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)
	if err := repoWith(st, keyA, nil).Create(ctx, &types.Secret{
		Name: "s", Namespace: "default", Data: map[string]string{"v": "1"},
	}); err != nil {
		t.Fatalf("seed v1 under keyA: %v", err)
	}
	open := &store.SecretKeyGate{}
	open.Set(true, "")
	b := repoWith(st, keyB, open)
	if err := b.Update(ctx, "default", "s", &types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"v": "2"}}); err != nil {
		t.Fatalf("replace v2 under keyB: %v", err)
	}

	versions, err := b.ListVersions(ctx, "default", "s")
	if err != nil {
		t.Fatalf("ListVersions must tolerate an old undecryptable version: %v", err)
	}
	var readable, metaOnly int
	for _, v := range versions {
		if len(v.Data) > 0 {
			readable++
		} else {
			metaOnly++
		}
	}
	if readable != 1 || metaOnly != 1 {
		t.Fatalf("want 1 readable + 1 metadata-only version, got readable=%d meta=%d (total %d)", readable, metaOnly, len(versions))
	}
}

// A record that can't even yield a name is skipped and named, not left to fail
// the whole namespace, so one broken record doesn't hide the rest.
func TestList_MalformedRecordSkippedAndNamed(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	key := keyOf(0xA)
	mustCreate(t, repoWith(st, key, nil), "default", "good")
	// Plant a record whose stored object has no name.
	if err := st.Create(ctx, types.ResourceTypeSecret, "default", "ghost", &types.StoredSecret{Namespace: "default"}); err != nil {
		t.Fatalf("plant malformed record: %v", err)
	}

	out, err := repoWith(st, key, nil).List(ctx, "default")
	if err == nil {
		t.Fatal("List should report the bad record, not succeed silently")
	}
	// The good secret is still listed whichever way the bad one is reported.
	names := make([]string, 0, len(out))
	for _, s := range out {
		names = append(names, s.Name)
	}
	if !contains(names, "good") {
		t.Fatalf("the good secret must still be listed, got %v", names)
	}
	var partial *PartialDecryptError
	if !errors.As(err, &partial) {
		t.Fatalf("the bad record must be reported, got %v", err)
	}
	// A record with no name can't be addressed, so it counts as damaged, not
	// undecryptable (the key is fine).
	if !contains(partial.Damaged, "default/<malformed record>") {
		t.Fatalf("a nameless record must be named among the damaged, got %v", partial.Damaged)
	}
	if len(partial.Undecryptable) != 0 {
		t.Fatalf("a nameless record is not an undecryptable one, got %v", partial.Undecryptable)
	}
}

// A record with a damaged field is skipped and named rather than failing the
// whole namespace, so `get secrets` still lists the sound ones (the dev bug was
// that one bad record took the whole list down).
func TestList_DamagedRecordSkippedAndNamed(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	key := keyOf(0xA)
	mustCreate(t, repoWith(st, key, nil), "default", "good")
	if err := st.Create(ctx, types.ResourceTypeSecret, "default", "damaged", map[string]any{
		"namespace": "default", "name": "damaged", "version": "not-an-int",
	}); err != nil {
		t.Fatalf("plant damaged record: %v", err)
	}

	out, err := repoWith(st, key, nil).List(ctx, "default")
	var partial *PartialDecryptError
	if !errors.As(err, &partial) {
		t.Fatalf("List err = %v, want PartialDecryptError", err)
	}
	names := make([]string, 0, len(out))
	for _, s := range out {
		names = append(names, s.Name)
	}
	if !contains(names, "good") {
		t.Fatalf("the good secret must still be listed, got %v", names)
	}
	if !contains(partial.Damaged, "default/damaged") {
		t.Fatalf("the damaged record must be named, got %v", partial.Damaged)
	}
	if len(partial.Undecryptable) != 0 {
		t.Fatalf("a damaged record is not undecryptable, got %v", partial.Undecryptable)
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// The gate blocks only once set unusable: a nil or undecided gate never blocks,
// so the refusal can't fire before runed has actually judged the key bad.
func TestSecretKeyGate_OnlyBlocksWhenSetUnusable(t *testing.T) {
	var nilGate *store.SecretKeyGate
	if nilGate.Blocked() != "" {
		t.Fatal("a nil gate must not block")
	}
	g := &store.SecretKeyGate{}
	if g.Blocked() != "" {
		t.Fatal("an undecided gate must not block")
	}
	g.Set(true, "ignored")
	if g.Blocked() != "" {
		t.Fatal("a usable gate must not block")
	}
	g.Set(false, "no key")
	if got := g.Blocked(); got != "no key" {
		t.Fatalf("a blocked gate must return its reason, got %q", got)
	}
}

// A record the key cannot decrypt reports ErrUndecryptable, distinct from
// not-found, so callers can say "exists but wrong key".
func TestGet_Undecryptable(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	repoWith(st, keyOf(0xA), nil).Create(ctx, &types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"k": "v"}})

	_, err := repoWith(st, keyOf(0xB), nil).Get(ctx, "default", "s")
	if !errors.Is(err, ErrUndecryptable) {
		t.Fatalf("Get with wrong key = %v, want ErrUndecryptable", err)
	}
}

// GetOwner returns the stored owner without decrypting and without the gate, so
// release planning can check ownership to replace or delete a record this key
// can't read — or one stored while the key is missing. A missing record is
// reported absent, not an error.
func TestGetOwner_NoDecryptNoGate(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)
	owner := &types.OwnedBy{Release: "demo", Revision: 1, Manager: types.ManagerRuneset}
	if err := repoWith(st, keyA, nil).Create(ctx, &types.Secret{
		Name: "s", Namespace: "default", Data: map[string]string{"k": "v"}, OwnedBy: owner,
	}); err != nil {
		t.Fatalf("seed under keyA: %v", err)
	}
	// keyB can't decrypt it and the gate is blocked, yet the owner still comes back.
	blocked := &store.SecretKeyGate{}
	blocked.Set(false, "the secret master key doesn't fit the stored secrets")
	got, found, err := repoWith(st, keyB, blocked).GetOwner(ctx, "default", "s")
	if err != nil || !found {
		t.Fatalf("GetOwner = (found=%v err=%v), want (true, nil)", found, err)
	}
	if got == nil || got.Release != "demo" {
		t.Fatalf("GetOwner owner = %+v, want release demo", got)
	}
	if _, found, err := repoWith(st, keyB, blocked).GetOwner(ctx, "default", "ghost"); found || err != nil {
		t.Fatalf("GetOwner(missing) = (found=%v err=%v), want (false, nil)", found, err)
	}
}

// While the key is blocked, a Get of a name that doesn't exist must report
// NotFound, not "key unusable": deleting a non-existent secret should not be met
// with a question about a record that was never there. An existing record stays
// behind the gate.
func TestGet_MissingReportsNotFoundWhileBlocked(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	key := keyOf(0xA)
	mustCreate(t, repoWith(st, key, nil), "default", "real")
	gate := &store.SecretKeyGate{}
	gate.Set(false, "the secret master key is missing")
	r := repoWith(st, key, gate)
	if _, err := r.Get(ctx, "default", "ghost"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Get(missing) while blocked = %v, want ErrNotFound", err)
	}
	if _, err := r.Get(ctx, "default", "real"); !errors.Is(err, ErrKeyUnusable) {
		t.Fatalf("Get(existing) while blocked = %v, want ErrKeyUnusable", err)
	}
}

// A record with a damaged field is counted as damaged (not unreadable) and does
// not fail the whole probe: the sound secret still makes the key usable, and the
// caller can tell a corrupt record from a wrong-key one. The damaged label
// carries the record's namespace/name when those fields survived.
func TestProbeDecryptable_DamagedRecordCountedSeparately(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	key := keyOf(0xA)
	mustCreate(t, repoWith(st, key, nil), "default", "good")
	// A record that is valid JSON but not a StoredSecret (version is a string
	// where an int is expected) — the kind a typed ListAll would choke on.
	if err := st.Create(ctx, types.ResourceTypeSecret, "default", "damaged", map[string]any{
		"namespace": "default", "name": "damaged", "version": "not-an-int",
	}); err != nil {
		t.Fatalf("plant damaged record: %v", err)
	}
	r, u, d, total, err := repoWith(st, key, nil).ProbeDecryptable(ctx)
	if err != nil {
		t.Fatalf("ProbeDecryptable must tolerate a damaged record, got err %v", err)
	}
	if r != 1 || total != 2 || len(u) != 0 || len(d) != 1 {
		t.Fatalf("probe = (readable=%d unreadable=%v damaged=%v total=%d), want (1, [], 1 entry, 2)", r, u, d, total)
	}
	if d[0] != "default/damaged" {
		t.Fatalf("damaged label = %q, want default/damaged", d[0])
	}
}

// A store that cannot be listed is a real error from the probe, distinct from a
// damaged record inside a readable list.
func TestProbeDecryptable_ListError(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("store unavailable")
	r := repoWith(errListAllStore{Store: store.NewTestStore(), err: boom}, keyOf(0xA), nil)
	if _, _, _, _, err := r.ProbeDecryptable(ctx); !errors.Is(err, boom) {
		t.Fatalf("ProbeDecryptable store error = %v, want %v", err, boom)
	}
}

type errListAllStore struct {
	store.Store
	err error
}

func (s errListAllStore) ListAll(context.Context, types.ResourceType, interface{}) error {
	return s.err
}

// With a usable key, a secret written under a different key can be replaced
// wholesale, keeping its owner (owner is plaintext metadata).
func TestUpdate_ReplacesUnreadable_KeepsOwner(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	keyA, keyB := keyOf(0xA), keyOf(0xB)

	owner := &types.OwnedBy{Release: "demo", Revision: 1, Manager: types.ManagerRuneset}
	if err := repoWith(st, keyA, nil).Create(ctx, &types.Secret{
		Name: "s", Namespace: "default", Data: map[string]string{"old": "1"}, OwnedBy: owner,
	}); err != nil {
		t.Fatalf("create under keyA: %v", err)
	}

	// keyB with an open gate replaces it (no owner supplied).
	open := &store.SecretKeyGate{}
	open.Set(true, "")
	b := repoWith(st, keyB, open)
	if err := b.Update(ctx, "default", "s", &types.Secret{Name: "s", Namespace: "default", Data: map[string]string{"new": "2"}}); err != nil {
		t.Fatalf("replace unreadable under keyB: %v", err)
	}
	got, err := b.Get(ctx, "default", "s")
	if err != nil {
		t.Fatalf("get after replace: %v", err)
	}
	if got.Data["new"] != "2" || got.Data["old"] != "" {
		t.Fatalf("data after replace = %v, want {new:2}", got.Data)
	}
	if got.OwnedBy == nil || got.OwnedBy.Release != "demo" {
		t.Fatalf("owner not preserved across replace: %+v", got.OwnedBy)
	}
}

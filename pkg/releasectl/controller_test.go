package releasectl

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

func newTestController(t *testing.T) (*Controller, *store.TestStore) {
	t.Helper()
	kek, err := crypto.RandomBytes(32)
	if err != nil {
		t.Fatalf("generate KEK: %v", err)
	}
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes:                kek,
		SecretEncryptionEnabled: true,
		SecretLimits: store.Limits{
			MaxObjectBytes:   1 << 20,
			MaxKeyNameLength: 256,
		},
	})
	orch := orchestrator.NewFakeOrchestrator()
	c := NewController(orch, st, log.NewTestLogger())
	// Bounded, so a service that never reaches Running fails the test instead
	// of outliving `go test`'s own timeout and wedging the package.
	c.verifyTimeout = 2 * time.Second
	c.teardownWait = 1500 * time.Millisecond
	c.teardownPoll = 50 * time.Millisecond
	return c, st
}

// newGatedController is newTestController with a shared SecretKeyGate the test
// can flip, so an uninstall can be driven with the master key blocked after a
// release already exists.
func newGatedController(t *testing.T) (*Controller, store.Store, *store.SecretKeyGate) {
	t.Helper()
	kek, err := crypto.RandomBytes(32)
	if err != nil {
		t.Fatalf("generate KEK: %v", err)
	}
	gate := &store.SecretKeyGate{}
	gate.Set(true, "") // usable during setup
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes:                kek,
		SecretEncryptionEnabled: true,
		KEKGate:                 gate,
		SecretLimits:            store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	c := NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger())
	c.verifyTimeout = 2 * time.Second
	c.teardownWait = 1500 * time.Millisecond
	c.teardownPoll = 50 * time.Millisecond
	return c, st, gate
}

func svcRef(ns, name string) types.OwnerRef {
	return types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: ns, Name: name}
}

func secretRef(ns, name string) types.OwnerRef {
	return types.OwnerRef{ResourceType: types.ResourceTypeSecret, Namespace: ns, Name: name}
}

// TestCast_CreatesDeployedRelease asserts a first cast produces a deployed
// Release record whose Owns set matches the desired resources.
func TestCast_CreatesDeployedRelease(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")

	spec := release.ReleaseSpec{
		Name:      "app",
		Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}},
	}
	payloads := Payloads{
		Services: map[string]*types.Service{
			sref.Key(): {Name: "web", Namespace: "default"},
		},
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static"},
		},
	}

	rel, plan, err := c.Cast(ctx, spec, payloads)
	if err != nil {
		t.Fatalf("Cast: %v", err)
	}
	if rel.Status != types.ReleaseStatusDeployed {
		t.Errorf("status: want deployed, got %q", rel.Status)
	}
	if rel.Revision != 1 {
		t.Errorf("revision: want 1, got %d", rel.Revision)
	}
	if len(rel.Owns) != 2 {
		t.Fatalf("owns: want 2, got %d (%v)", len(rel.Owns), rel.Owns)
	}
	if plan == nil || !plan.Applyable() {
		t.Errorf("plan should be applyable")
	}

	// The persisted record should be retrievable and deployed.
	repo := repos.NewReleaseRepo(c.releases.Core())
	got, err := repo.GetByName(ctx, "default", "app")
	if err != nil {
		t.Fatalf("GetByName: %v", err)
	}
	if got.Status != types.ReleaseStatusDeployed {
		t.Errorf("persisted status: want deployed, got %q", got.Status)
	}

	// The owned service should carry the OwnedBy stamp.
	svc, err := c.orch.GetService(ctx, "default", "web")
	if err != nil {
		t.Fatalf("GetService: %v", err)
	}
	if svc.Metadata == nil || svc.Metadata.OwnedBy == nil {
		t.Fatalf("service missing OwnedBy stamp")
	}
	if svc.Metadata.OwnedBy.Release != "app" || svc.Metadata.OwnedBy.Revision != 1 {
		t.Errorf("OwnedBy: want app/1, got %s/%d", svc.Metadata.OwnedBy.Release, svc.Metadata.OwnedBy.Revision)
	}
}

// TestUninstall_SoftMarks asserts uninstall prunes owned resources and leaves a
// soft-marked tombstone by default (Decision D4).
func TestUninstall_SoftMarks(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{
		Name:      "app",
		Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}},
	}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static"}},
	}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("Cast: %v", err)
	}

	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{}); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}

	repo := repos.NewReleaseRepo(c.releases.Core())
	got, err := repo.GetByName(ctx, "default", "app")
	if err != nil {
		t.Fatalf("record should remain as tombstone: %v", err)
	}
	if got.Status != types.ReleaseStatusUninstalled {
		t.Errorf("status: want uninstalled, got %q", got.Status)
	}
	if len(got.Owns) != 0 {
		t.Errorf("owns should be cleared, got %v", got.Owns)
	}

	// Owned service should be gone.
	if _, err := c.orch.GetService(ctx, "default", "web"); err == nil {
		t.Errorf("service should have been pruned")
	}
	// Owned secret should be gone.
	if _, err := c.secrets.Get(ctx, "default", "creds"); err == nil {
		t.Errorf("secret should have been pruned")
	}
}

// An uninstall also removes what an earlier cast didn't get to prune.
func TestUninstall_RemovesPendingPrunes(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	web, old := secretRef("default", "web"), secretRef("default", "old")
	payloads := Payloads{Secrets: map[string]*types.Secret{
		web.Key(): {Name: "web", Namespace: "default", Type: "static"},
		old.Key(): {Name: "old", Namespace: "default", Type: "static"},
	}}
	if _, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: web}, {Ref: old}}}, payloads); err != nil {
		t.Fatal(err)
	}
	if err := c.releases.UpdateFunc(ctx, "default", "app", func(r *types.Release) error {
		r.Owns, r.PendingPrune = []types.OwnerRef{web}, []types.OwnerRef{old}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"web", "old"} {
		if _, err := c.secrets.Get(ctx, "default", name); err == nil {
			t.Errorf("secret %s is still there", name)
		}
	}
	rec, err := c.releases.GetByName(ctx, "default", "app")
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Cleanup()) != 0 {
		t.Errorf("the record still lists %v", rec.Cleanup())
	}
}

// TestUninstall_Purge removes the record entirely.
func TestUninstall_Purge(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	spec := release.ReleaseSpec{
		Name:      "app",
		Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}},
	}
	payloads := Payloads{Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}}}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("Cast: %v", err)
	}

	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{Purge: true}); err != nil {
		t.Fatalf("Uninstall purge: %v", err)
	}
	if _, err := c.releases.GetByName(ctx, "default", "app"); err == nil {
		t.Errorf("record should have been purged")
	}
}

// A secret owned by a release but stored under a different master key (so this
// controller can't decrypt it) must still be replaceable by a cast and removable
// by an uninstall: the ownership check reads only the stored owner, not the data.
// Previously liveLookup decrypted the record and turned ErrUndecryptable into an
// error, stranding both paths — and an uninstall removes services before secrets,
// so it stopped half-way.
func TestCastAndUninstall_HandleUndecryptableSecret(t *testing.T) {
	c, st := newTestController(t)
	ctx := context.Background()

	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{
		Name:      "app",
		Namespace: "default",
		Resources: []release.DesiredResource{{Ref: scrref}},
	}
	payloads := func(v string) Payloads {
		return Payloads{Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": v}},
		}}
	}

	// Revision 1 under the controller's own key: the record is owned by the release.
	if _, _, err := c.Cast(ctx, spec, payloads("1")); err != nil {
		t.Fatalf("cast r1: %v", err)
	}

	// Rewrite the stored record under a different key (ownership metadata is
	// plaintext, so Update preserves it): the controller's key can no longer
	// decrypt it — the shape a key rotation or a store restored from elsewhere takes.
	otherKey, err := crypto.RandomBytes(32)
	if err != nil {
		t.Fatalf("other key: %v", err)
	}
	foreign := repos.NewSecretRepo(st, repos.WithKEKBytes(otherKey))
	makeUndecryptable := func(v string) {
		t.Helper()
		if err := foreign.Update(ctx, "default", "creds",
			&types.Secret{Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": v}}); err != nil {
			t.Fatalf("rewrite under foreign key: %v", err)
		}
		if _, err := c.secrets.Get(ctx, "default", "creds"); !errors.Is(err, repos.ErrUndecryptable) {
			t.Fatalf("precondition: controller Get = %v, want ErrUndecryptable", err)
		}
	}
	makeUndecryptable("foreign")

	// A cast of a new revision must replace the undecryptable record, not strand
	// on an ownership check that first tried to decrypt it.
	if _, _, err := c.Cast(ctx, spec, payloads("2")); err != nil {
		t.Fatalf("cast r2 over an undecryptable secret: %v", err)
	}
	if got, err := c.secrets.Get(ctx, "default", "creds"); err != nil || got.Data["k"] != "2" {
		t.Fatalf("creds after cast r2 = (%+v, %v), want k:2 readable", got, err)
	}

	// Make it undecryptable again, then prove uninstall still deletes it.
	makeUndecryptable("foreign2")
	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{}); err != nil {
		t.Fatalf("uninstall with an undecryptable secret: %v", err)
	}
	if _, err := c.secrets.Get(ctx, "default", "creds"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("creds after uninstall = %v, want ErrNotFound (deleted)", err)
	}
}

// An uninstall that would delete secrets while the master key is unusable must
// refuse before anything is pruned — for both a missing and a wrong key — so it
// can't delete the services and then stop at the first secret, nor delete
// secrets the correct key could still have opened. The services must remain.
func TestUninstall_RefusesSecretPruneWhileKeyBlocked(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"missing key", "the secret master key is missing"},
		{"wrong key", "the secret master key doesn't fit the stored secrets"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertUninstallRefusedThenRepeat(t, tc.reason) })
	}
}

// assertUninstallRefusedThenRepeat casts a release with a secret, blocks the key
// with reason, and checks that Uninstall refuses (leaving the service and the
// release), then that deleting the secret by name lets a repeat uninstall prune
// the service — the refusal keys off what's in the store, not the stale refs.
func assertUninstallRefusedThenRepeat(t *testing.T, reason string) {
	t.Helper()
	c, st, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}},
	}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("cast: %v", err)
	}

	gate.Set(false, reason) // the key goes unusable after the release exists

	err := c.Uninstall(ctx, "default", "app", UninstallOptions{})
	if err == nil {
		t.Fatal("Uninstall should refuse while the key is blocked and the release has secrets")
	}
	if !strings.Contains(err.Error(), reason) {
		t.Fatalf("error %q should carry the gate reason %q", err.Error(), reason)
	}
	if !strings.Contains(err.Error(), scrref.Key()) {
		t.Fatalf("error %q should name the blocked secret %q", err.Error(), scrref.Key())
	}
	if _, gerr := c.orch.GetService(ctx, "default", "web"); gerr != nil {
		t.Fatalf("service should remain after a refusal: %v", gerr)
	}
	rel, gerr := c.releases.GetByName(ctx, "default", "app")
	if gerr != nil {
		t.Fatalf("release should remain after a refusal: %v", gerr)
	}
	if rel.Status == types.ReleaseStatusUninstalled || rel.Status == types.ReleaseStatusUninstalling {
		t.Fatalf("release status changed to %q despite the refusal", rel.Status)
	}

	// The way out the message gives: delete the secret by name (which the gate
	// allows), then repeat; the second uninstall must now prune the service.
	if derr := st.Delete(ctx, types.ResourceTypeSecret, "default", "creds"); derr != nil {
		t.Fatalf("delete secret by name: %v", derr)
	}
	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{}); err != nil {
		t.Fatalf("repeat uninstall after deleting the secret by name should succeed: %v", err)
	}
	if _, gerr := c.orch.GetService(ctx, "default", "web"); gerr == nil {
		t.Fatal("service should have been pruned on the repeat")
	}
}

// The uninstall refusal names every blocked secret it owns, so the operator
// knows exactly which to delete by name before repeating.
func TestUninstall_RefusalNamesEveryBlockedSecret(t *testing.T) {
	c, _, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	creds := secretRef("default", "creds")
	token := secretRef("default", "token")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: creds}, {Ref: token}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets: map[string]*types.Secret{
			creds.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}},
			token.Key(): {Name: "token", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}},
		},
	}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("cast: %v", err)
	}
	gate.Set(false, "the secret master key is missing")

	err := c.Uninstall(ctx, "default", "app", UninstallOptions{})
	if err == nil {
		t.Fatal("uninstall should refuse while the key is blocked")
	}
	for _, ref := range []types.OwnerRef{creds, token} {
		if !strings.Contains(err.Error(), ref.Key()) {
			t.Fatalf("error %q should name the blocked secret %q", err.Error(), ref.Key())
		}
	}
}

// A release with no secrets uninstalls normally even while the key is blocked:
// deletes need no key, and the refusal is only for secrets.
func TestUninstall_SecretlessReleaseProceedsWhileKeyBlocked(t *testing.T) {
	c, _, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}}}
	payloads := Payloads{Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}}}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("cast: %v", err)
	}
	gate.Set(false, "the secret master key is missing")
	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{}); err != nil {
		t.Fatalf("uninstall of a secretless release should proceed while blocked: %v", err)
	}
	if _, gerr := c.orch.GetService(ctx, "default", "web"); gerr == nil {
		t.Fatal("service should have been pruned")
	}
}

// A cast or rollback that would drop a secret is refused up front while the key
// is blocked (so a wrong key can't delete a secret the right key could open, and
// a missing key can't leave the release changed with the secret stranded), and
// the dry run shows the refusal as a note rather than applying it.
func TestCast_RefusesSecretPruneWhileKeyBlocked(t *testing.T) {
	c, _, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	withSecret := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}},
	}
	if _, _, err := c.Cast(ctx, withSecret, payloads); err != nil {
		t.Fatalf("initial cast: %v", err)
	}

	gate.Set(false, "the secret master key is missing")

	// The next revision drops the secret (service only), which would prune it.
	dropSecret := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}}}
	svcOnly := Payloads{Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}}}

	// Dry run: a note on the secret prune, nothing applied.
	plan, err := c.Plan(ctx, dropSecret)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	noted := false
	for _, ch := range plan.Changes {
		if ch.Action == release.ActionPrune && ch.Ref.ResourceType == types.ResourceTypeSecret {
			for _, n := range ch.Notes {
				if strings.Contains(n, "master key is unusable") {
					noted = true
				}
			}
		}
	}
	if !noted {
		t.Fatal("dry run should note that the secret prune would be refused while the key is blocked")
	}

	// The real cast is refused, and the secret is still there.
	if _, _, err := c.Cast(ctx, dropSecret, svcOnly); err == nil {
		t.Fatal("cast dropping a secret should be refused while the key is blocked")
	}
	if _, found, gerr := c.secrets.GetOwner(ctx, "default", "creds"); gerr != nil || !found {
		t.Fatalf("secret should still exist after a refused cast (found=%v err=%v)", found, gerr)
	}
}

// A secret now owned by a same-named release in another namespace must not
// block this release's uninstall: the refusal keys off name AND namespace, so
// it never tells the operator to delete another release's secret.
func TestUninstall_SkipsSecretOwnedByAnotherNamespacesRelease(t *testing.T) {
	c, _, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}},
	}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("cast: %v", err)
	}
	// A release of the same name in another namespace took the secret over
	// (deleted + recreated it): restamp the stored owner to app in "other".
	if err := c.secrets.Update(ctx, "default", "creds", &types.Secret{
		Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"},
		OwnedBy: &types.OwnedBy{Release: "app", Namespace: "other", Revision: 1, Manager: types.ManagerRuneset},
	}); err != nil {
		t.Fatalf("restamp owner: %v", err)
	}

	gate.Set(false, "the secret master key is missing")

	// default/app no longer owns the secret, so its uninstall must not refuse and
	// must prune the service.
	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{}); err != nil {
		t.Fatalf("uninstall should skip a secret owned by another namespace's release: %v", err)
	}
	if _, gerr := c.orch.GetService(ctx, "default", "web"); gerr == nil {
		t.Fatal("service should have been pruned")
	}
}

// A refused uninstall (a secret prune the unusable key blocks) must stop before
// keepForUninstall marks any volume. Otherwise a key problem would leave the
// release's volumes marked kept even though the uninstall never went through.
func TestUninstall_RefusedByKeyBlock_MarksNoVolumeKept(t *testing.T) {
	c, st, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}},
	}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("cast: %v", err)
	}
	// A volume the release's service made, so keepForUninstall would mark it.
	vol := &types.Volume{Name: "data-web-0", Namespace: "default", StorageClassName: "local", Size: "1Gi",
		AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyDelete, OwnerService: "default/web"}
	if err := st.Create(ctx, types.ResourceTypeVolume, "default", "data-web-0", vol); err != nil {
		t.Fatalf("create volume: %v", err)
	}

	gate.Set(false, "the secret master key is missing")
	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true}); err == nil || !strings.Contains(err.Error(), "refusing to uninstall") {
		t.Fatalf("uninstall should be refused while the key is blocked, got %v", err)
	}
	if got, gerr := c.volumes.Get(ctx, "default", "data-web-0"); gerr != nil {
		t.Fatalf("get volume: %v", gerr)
	} else if got.Kept != nil {
		t.Fatal("a refused uninstall must not mark any volume kept")
	}

	// With the key restored, the same uninstall keeps the volume — proof the
	// refusal, not the setup, is why it was left unmarked.
	gate.Set(true, "")
	if err := c.Uninstall(ctx, "default", "app", UninstallOptions{KeepVolumes: true}); err != nil {
		t.Fatalf("uninstall after restoring the key: %v", err)
	}
	if got, gerr := c.volumes.Get(ctx, "default", "data-web-0"); gerr != nil {
		t.Fatalf("get volume: %v", gerr)
	} else if got.Kept == nil {
		t.Fatal("with the key usable, the kept volume should be marked")
	}
}

// corruptSecret replaces a stored secret with a record that won't deserialize,
// so GetOwner (a plain read, no decrypt) returns a hard error.
func corruptSecret(t *testing.T, st store.Store, ns, name string) {
	t.Helper()
	ctx := context.Background()
	if err := st.Delete(ctx, types.ResourceTypeSecret, ns, name); err != nil {
		t.Fatalf("delete before corrupt: %v", err)
	}
	if err := st.Create(ctx, types.ResourceTypeSecret, ns, name, map[string]any{
		"namespace": ns, "name": name, "version": "not-an-int",
	}); err != nil {
		t.Fatalf("plant corrupt record: %v", err)
	}
}

// A read error while checking secret ownership must surface, not be swallowed
// into a silent skip — otherwise a record the check can't read would slip past
// the key-block guard.
func TestUninstall_SurfacesGetOwnerError(t *testing.T) {
	c, st, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}},
	}
	if _, _, err := c.Cast(ctx, spec, payloads); err != nil {
		t.Fatalf("cast: %v", err)
	}
	corruptSecret(t, st, "default", "creds")
	gate.Set(false, "the secret master key is missing")

	err := c.Uninstall(ctx, "default", "app", UninstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "check secret") {
		t.Fatalf("uninstall should surface the ownership-read error, got %v", err)
	}
}

func TestCast_SurfacesGetOwnerError(t *testing.T) {
	c, st, gate := newGatedController(t)
	ctx := context.Background()
	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	withSecret := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}}}
	payloads := Payloads{
		Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}},
		Secrets:  map[string]*types.Secret{scrref.Key(): {Name: "creds", Namespace: "default", Type: "static", Data: map[string]string{"k": "v"}}},
	}
	if _, _, err := c.Cast(ctx, withSecret, payloads); err != nil {
		t.Fatalf("initial cast: %v", err)
	}
	corruptSecret(t, st, "default", "creds")
	gate.Set(false, "the secret master key is missing")

	// A cast that drops the secret would prune it. Reading its record fails (the
	// plan build reaches it before the ownership check), so the cast must surface
	// an error, never silently proceed to delete a secret it couldn't verify.
	dropSecret := release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}}}
	svcOnly := Payloads{Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}}}
	if _, _, err := c.Cast(ctx, dropSecret, svcOnly); err == nil {
		t.Fatal("cast should surface the secret-read error, not silently drop the secret")
	}
}

// TestPlan_NoApply computes a plan without persisting or applying anything.
func TestPlan_NoApply(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	plan, err := c.Plan(ctx, release.ReleaseSpec{
		Name:      "app",
		Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Action != release.ActionCreate {
		t.Errorf("want a single create change, got %v", plan.Changes)
	}
	// Plan must not have persisted a record.
	if _, err := c.releases.GetByName(ctx, "default", "app"); err == nil {
		t.Errorf("Plan should not persist a release record")
	}
}

// --- atomic rollback against the real applier (--atomic, D3) ---

// An atomic cast whose apply fails midway deletes the resources it created.
// The service payload is deliberately missing, so the secret (rank 4) applies
// first and the service (rank 5) fails — the secret must then be rolled back.
func TestCast_Atomic_ApplyFailureCleansUpCreates(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	spec := release.ReleaseSpec{
		Name:      "app",
		Namespace: "default",
		Atomic:    true,
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}},
	}
	payloads := Payloads{
		// No service payload → Apply fails after the secret has been created.
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static",
				Data: map[string]string{"password": "hunter2"}},
		},
	}

	rel, _, err := c.Cast(ctx, spec, payloads)
	if err == nil {
		t.Fatal("expected cast to fail (missing service payload)")
	}
	if rel == nil || rel.Status != types.ReleaseStatusFailed {
		t.Fatalf("want failed release record, got %+v", rel)
	}
	// The created secret must be gone again.
	if _, err := c.secrets.Get(ctx, "default", "creds"); err == nil {
		t.Errorf("secret should have been rolled back (deleted)")
	}
	// Rolled back to nothing: the failed record owns nothing.
	if len(rel.Owns) != 0 {
		t.Errorf("owns after first-install rollback: want 0, got %v", rel.Owns)
	}
}

// An atomic upgrade whose apply fails after updating a secret restores the
// secret's previous revision — INCLUDING its Data values (json:"-", stored
// encrypted separately) and the previous OwnedBy stamp.
func TestCast_Atomic_UpdateFailureRestoresSecret(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	scrref := secretRef("default", "creds")
	v1 := Payloads{
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static",
				Data: map[string]string{"password": "v1-value"}},
		},
	}
	if _, _, err := c.Cast(ctx, release.ReleaseSpec{
		Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: scrref}},
	}, v1); err != nil {
		t.Fatalf("cast v1: %v", err)
	}

	// Revision 2 (atomic): update the secret AND add a service whose payload is
	// missing — the secret update lands, then the service apply fails.
	sref := svcRef("default", "web")
	v2 := Payloads{
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static",
				Data: map[string]string{"password": "v2-value"}},
		},
	}
	rel, _, err := c.Cast(ctx, release.ReleaseSpec{
		Name: "app", Namespace: "default", Atomic: true,
		Resources: []release.DesiredResource{{Ref: scrref}, {Ref: sref}},
	}, v2)
	if err == nil {
		t.Fatal("expected cast v2 to fail (missing service payload)")
	}
	if rel == nil || rel.Status != types.ReleaseStatusFailed {
		t.Fatalf("want failed release record, got %+v", rel)
	}

	// The secret must be back at revision 1's state: v1 Data and OwnedBy rev 1.
	got, err := c.secrets.Get(ctx, "default", "creds")
	if err != nil {
		t.Fatalf("secret should still exist after rollback: %v", err)
	}
	if got.Data["password"] != "v1-value" {
		t.Errorf("secret data: want restored %q, got %q", "v1-value", got.Data["password"])
	}
	if got.OwnedBy == nil || got.OwnedBy.Revision != 1 {
		t.Errorf("OwnedBy: want revision 1 restored, got %+v", got.OwnedBy)
	}
	// The failed record's owned set reflects restored reality (revision 1's).
	if len(rel.Owns) != 1 || rel.Owns[0].Key() != scrref.Key() {
		t.Errorf("owns after rollback: want just the secret, got %v", rel.Owns)
	}
}

// Without --atomic the same failure leaves the half-applied state in place
// (today's default), so operators can inspect what landed.
func TestCast_NonAtomic_LeavesPartialState(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")
	payloads := Payloads{
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static",
				Data: map[string]string{"password": "hunter2"}},
		},
	}
	rel, _, err := c.Cast(ctx, release.ReleaseSpec{
		Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}},
	}, payloads)
	if err == nil {
		t.Fatal("expected cast to fail (missing service payload)")
	}
	if rel == nil || rel.Status != types.ReleaseStatusFailed {
		t.Fatalf("want failed release record, got %+v", rel)
	}
	// The created secret stays (no rollback by default).
	if _, err := c.secrets.Get(ctx, "default", "creds"); err != nil {
		t.Errorf("secret should remain without --atomic: %v", err)
	}
}

// A failed atomic cast must always be able to roll back — even when a service in
// the release carries a networkPolicy that today's validation would refuse on a
// fresh cast. The rollback restores the stored objects on the server; it does
// not re-read or re-validate a castfile, so stricter rules cannot strand an
// operator mid-upgrade. Payload validation runs only at the API boundary
// (ValidatePayloads), which is not on this path.
func TestCast_Atomic_RollbackRestoresStoredStateDespiteStricterRules(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()

	sref := svcRef("default", "web")
	scrref := secretRef("default", "creds")

	// A peer mixing cidr with an identity selector — refused today. Assert the
	// precondition so this test fails loudly if that rule is ever relaxed.
	badNP := &types.ServiceNetworkPolicy{
		Egress: []types.EgressRule{{To: []types.NetworkPolicyPeer{{Service: "db", CIDR: "10.0.0.0/8"}}}},
	}
	if err := badNP.Validate(); err == nil {
		t.Fatal("precondition: this networkPolicy should fail Validate()")
	}
	webPayload := map[string]*types.Service{
		sref.Key(): {Name: "web", Namespace: "default", NetworkPolicy: badNP},
	}

	// Revision 1: web (with the now-invalid NP) and a secret. The controller
	// applies typed payloads without running ValidatePayloads, so revision 1 is
	// stored just as an older build would have stored it.
	v1 := Payloads{
		Services: webPayload,
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static",
				Data: map[string]string{"password": "v1-value"}},
		},
	}
	if _, _, err := c.Cast(ctx, release.ReleaseSpec{
		Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}},
	}, v1); err != nil {
		t.Fatalf("cast v1: %v", err)
	}

	// Revision 2 (atomic): update the secret and keep web, then fail on a second
	// service whose payload is missing. The secret update lands first (secrets
	// apply before services), then the missing service fails → atomic rollback.
	goneRef := svcRef("default", "gone")
	v2 := Payloads{
		Services: webPayload,
		Secrets: map[string]*types.Secret{
			scrref.Key(): {Name: "creds", Namespace: "default", Type: "static",
				Data: map[string]string{"password": "v2-value"}},
		},
	}
	rel, _, err := c.Cast(ctx, release.ReleaseSpec{
		Name: "app", Namespace: "default", Atomic: true,
		Resources: []release.DesiredResource{{Ref: sref}, {Ref: scrref}, {Ref: goneRef}},
	}, v2)
	if err == nil {
		t.Fatal("expected cast v2 to fail (missing service payload)")
	}
	if rel == nil || rel.Status != types.ReleaseStatusFailed {
		t.Fatalf("want failed release record, got %+v", rel)
	}

	// The secret is back at revision 1 — the rollback restored stored state.
	got, err := c.secrets.Get(ctx, "default", "creds")
	if err != nil {
		t.Fatalf("secret should exist after rollback: %v", err)
	}
	if got.Data["password"] != "v1-value" {
		t.Errorf("secret: want restored %q, got %q", "v1-value", got.Data["password"])
	}

	// web and its invalid-by-new-rules networkPolicy survive intact: restoring
	// stored state never put the spec back through validation.
	web, err := c.orch.GetService(ctx, "default", "web")
	if err != nil {
		t.Fatalf("web should still exist after rollback: %v", err)
	}
	if web.NetworkPolicy == nil || len(web.NetworkPolicy.Egress) != 1 ||
		web.NetworkPolicy.Egress[0].To[0].CIDR == "" {
		t.Errorf("web lost its stored networkPolicy through rollback: %+v", web.NetworkPolicy)
	}
}

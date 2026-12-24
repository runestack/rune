package release

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func secretRef(ns, name string) types.OwnerRef {
	return types.OwnerRef{ResourceType: types.ResourceTypeSecret, Namespace: ns, Name: name}
}

// fakeRecords is an in-memory ReleaseRecords.
type fakeRecords struct{ rels map[string]*types.Release }

func newFakeRecords() *fakeRecords { return &fakeRecords{rels: map[string]*types.Release{}} }

func (f *fakeRecords) Get(_ context.Context, ns, name string) (*types.Release, bool, error) {
	r, ok := f.rels[ns+"/"+name]
	if !ok {
		return nil, false, nil
	}
	return r, true, nil
}

func (f *fakeRecords) Save(_ context.Context, rel *types.Release, expect int) error {
	cur, ok := f.rels[rel.Namespace+"/"+rel.Name]
	if (ok && cur.Revision != expect) || (!ok && expect != 0) {
		return ErrReleaseConflict
	}
	if ok && expect == rel.Revision && cur.Operation != rel.Operation {
		return ErrReleaseConflict
	}
	cp := *rel
	f.rels[rel.Namespace+"/"+rel.Name] = &cp
	return nil
}

// fakeApplier records an ordered event log so tests can assert prune-last.
type fakeApplier struct {
	events        []string
	pruned        []types.OwnerRef
	reverted      []types.OwnerRef
	verified      bool
	failApplyKey  string
	failPruneKey  string
	failRevertKey string
	failVerify    bool
}

func (a *fakeApplier) Apply(_ context.Context, c PlannedChange) error {
	if a.failApplyKey != "" && c.Ref.Key() == a.failApplyKey {
		return errors.New("apply boom")
	}
	a.events = append(a.events, "apply:"+c.Ref.Key())
	return nil
}

func (a *fakeApplier) Prune(_ context.Context, ref types.OwnerRef) error {
	if a.failPruneKey != "" && ref.Key() == a.failPruneKey {
		return errors.New("prune boom")
	}
	a.events = append(a.events, "prune:"+ref.Key())
	a.pruned = append(a.pruned, ref)
	return nil
}

func (a *fakeApplier) Verify(_ context.Context, _ []types.OwnerRef) error {
	if a.failVerify {
		return errors.New("unhealthy")
	}
	a.events = append(a.events, "verify")
	a.verified = true
	return nil
}

func (a *fakeApplier) Revert(_ context.Context, ref types.OwnerRef) error {
	if a.failRevertKey != "" && ref.Key() == a.failRevertKey {
		return errors.New("revert boom")
	}
	a.events = append(a.events, "revert:"+ref.Key())
	a.reverted = append(a.reverted, ref)
	return nil
}

func TestReconcile_FirstInstall_OrdersAndDeploys(t *testing.T) {
	spec := ReleaseSpec{
		Name:      "rel",
		Namespace: "default",
		// Intentionally out of dependency order to prove the reconciler sorts.
		Resources: desired(svcRef("default", "web"), secretRef("default", "creds")),
	}
	recs := newFakeRecords()
	applier := &fakeApplier{}

	rel, _, err := Reconcile(context.Background(), spec, recs, fakeLive{}, applier, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rel.Status != types.ReleaseStatusDeployed {
		t.Errorf("status: want deployed, got %q", rel.Status)
	}
	if rel.Revision != 1 {
		t.Errorf("revision: want 1, got %d", rel.Revision)
	}
	// Secret applies before Service regardless of input order.
	want := []string{"apply:secret/default/creds", "apply:service/default/web", "verify"}
	if strings.Join(applier.events, ",") != strings.Join(want, ",") {
		t.Errorf("event order:\n got %v\nwant %v", applier.events, want)
	}
	if len(rel.Owns) != 2 {
		t.Errorf("owns: want 2, got %d", len(rel.Owns))
	}
}

func TestReconcile_Upgrade_PrunesAfterVerify(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	recs.rels["default/rel"] = &types.Release{
		Name: "rel", Namespace: "default", Revision: 1,
		Status: types.ReleaseStatusDeployed, Owns: []types.OwnerRef{a, b},
	}
	applier := &fakeApplier{}

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a), // b dropped
	}, recs, fakeLive{}, applier, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rel.Revision != 2 {
		t.Errorf("revision: want 2, got %d", rel.Revision)
	}
	// Verify must precede the prune of b.
	want := []string{"apply:service/default/a", "verify", "prune:service/default/b"}
	if strings.Join(applier.events, ",") != strings.Join(want, ",") {
		t.Errorf("event order:\n got %v\nwant %v", applier.events, want)
	}
}

func TestReconcile_ApplyFailure_DoesNotPrune(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	recs.rels["default/rel"] = &types.Release{
		Name: "rel", Namespace: "default", Revision: 1,
		Status: types.ReleaseStatusDeployed, Owns: []types.OwnerRef{a, b},
	}
	applier := &fakeApplier{failApplyKey: a.Key()}

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, recs, fakeLive{}, applier, nil)
	if err == nil {
		t.Fatal("expected apply error")
	}
	if rel.Status != types.ReleaseStatusFailed {
		t.Errorf("status: want failed, got %q", rel.Status)
	}
	if len(applier.pruned) != 0 {
		t.Errorf("nothing should be pruned on apply failure, got %v", applier.pruned)
	}
}

func TestReconcile_DetachRefusesPrune(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	recs.rels["default/rel"] = &types.Release{
		Name: "rel", Namespace: "default", Revision: 1, Owns: []types.OwnerRef{a, b},
	}
	_, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a), Detach: true,
	}, recs, fakeLive{}, &fakeApplier{}, nil)
	if !errors.Is(err, ErrDetachWouldPrune) {
		t.Errorf("want ErrDetachWouldPrune, got %v", err)
	}
}

func TestReconcile_ConflictIsNotApplied(t *testing.T) {
	a := svcRef("default", "a")
	live := fakeLive{a.Key(): {Exists: true, OwnedBy: nil}} // unmanaged collision
	_, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, newFakeRecords(), live, &fakeApplier{}, nil)
	if !errors.Is(err, ErrConflicts) {
		t.Errorf("want ErrConflicts, got %v", err)
	}
}

// Prepare records the pending intent before any apply; Execute then deploys.
// This split is what lets --detach return the pending release immediately and
// run Execute in the background (C3-a).
func TestPrepare_RecordsPendingThenExecuteDeploys(t *testing.T) {
	a := svcRef("default", "web")
	recs := newFakeRecords()
	prep, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, recs, fakeLive{}, nil)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prep.Release == nil || prep.Release.Status != types.ReleaseStatusPending {
		t.Fatalf("want pending release, got %+v", prep.Release)
	}
	// Pending intent must be persisted before any apply (so a detached caller's
	// `release get` sees it immediately).
	if got := recs.rels["default/rel"]; got == nil || got.Status != types.ReleaseStatusPending {
		t.Errorf("pending record not persisted: %+v", got)
	}
	applier := &fakeApplier{}
	rel, err := prep.Execute(context.Background(), applier)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if rel.Status != types.ReleaseStatusDeployed {
		t.Errorf("want deployed after execute, got %q", rel.Status)
	}
	if !applier.verified {
		t.Errorf("execute should have verified owned resources")
	}
}

// A detach plan that would prune is rejected at Prepare time, before any
// background handoff (C3).
func TestPrepare_DetachWithPruneRefused(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	recs.rels["default/rel"] = &types.Release{
		Name: "rel", Namespace: "default", Revision: 1, Owns: []types.OwnerRef{a, b},
	}
	_, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a), Detach: true,
	}, recs, fakeLive{}, nil)
	if !errors.Is(err, ErrDetachWouldPrune) {
		t.Errorf("want ErrDetachWouldPrune, got %v", err)
	}
}

// A denied admit must leave nothing behind: no pending record, no bumped
// revision, and nothing applied.
func TestReconcile_AdmitDenialRecordsNothing(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	prev := &types.Release{Name: "rel", Namespace: "default", Revision: 3, Status: types.ReleaseStatusDeployed, Owns: []types.OwnerRef{a, b}}
	recs.rels["default/rel"] = prev
	denied := errors.New("denied")
	var seen *Plan
	applier := &fakeApplier{}
	_, plan, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, recs, fakeLive{}, applier, func(_ context.Context, p *Plan) error {
		seen = p
		return denied
	})
	if !errors.Is(err, denied) {
		t.Fatalf("want admit error, got %v", err)
	}
	if seen == nil || !seen.HasPrune() {
		t.Fatalf("admit must see the full plan, prune included; got %+v", seen)
	}
	if plan != nil {
		t.Errorf("a denied caller must not get the plan back: %+v", plan)
	}
	if got := recs.rels["default/rel"]; got != prev || got.Revision != 3 || got.Status != types.ReleaseStatusDeployed {
		t.Errorf("record changed after denial: %+v", got)
	}
	if len(applier.events) != 0 {
		t.Errorf("nothing may be applied after denial: %v", applier.events)
	}
}

// Admission runs before the conflict check: a conflict reason names the
// release that owns a resource, which a denied caller must not learn.
func TestPrepare_AdmitRunsBeforeConflicts(t *testing.T) {
	a := svcRef("default", "taken")
	live := fakeLive{a.Key(): {Exists: true, OwnedBy: &types.OwnedBy{Release: "other"}}}
	denied := errors.New("denied")
	prep, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, newFakeRecords(), live, func(context.Context, *Plan) error { return denied })
	if !errors.Is(err, denied) || prep != nil {
		t.Fatalf("want the admit denial and no plan, got %v (prep %+v)", err, prep)
	}
}

// --- atomic rollback (Decision D3, --atomic) ---

// An atomic apply failure reverts everything executed so far — including the
// failing change itself (it may have half-applied) — in reverse order.
func TestReconcile_Atomic_ApplyFailureReverts(t *testing.T) {
	creds, web := secretRef("default", "creds"), svcRef("default", "web")
	applier := &fakeApplier{failApplyKey: web.Key()} // secret lands, service fails
	recs := newFakeRecords()

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Atomic: true,
		Resources: desired(web, creds),
	}, recs, fakeLive{}, applier, nil)
	if err == nil {
		t.Fatal("expected apply error")
	}
	if rel.Status != types.ReleaseStatusFailed {
		t.Errorf("status: want failed, got %q", rel.Status)
	}
	// Reverse execution order: the failing service first, then the secret.
	want := []string{"apply:secret/default/creds", "revert:service/default/web", "revert:secret/default/creds"}
	if strings.Join(applier.events, ",") != strings.Join(want, ",") {
		t.Errorf("event order:\n got %v\nwant %v", applier.events, want)
	}
	if !strings.Contains(err.Error(), "rolled back") {
		t.Errorf("error should note the rollback, got: %v", err)
	}
	// First install fully rolled back: the failed record owns nothing.
	if len(rel.Owns) != 0 {
		t.Errorf("owns after first-install rollback: want 0, got %v", rel.Owns)
	}
}

// An atomic verify failure reverts every applied change.
func TestReconcile_Atomic_VerifyFailureReverts(t *testing.T) {
	creds, web := secretRef("default", "creds"), svcRef("default", "web")
	applier := &fakeApplier{failVerify: true}

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Atomic: true,
		Resources: desired(web, creds),
	}, newFakeRecords(), fakeLive{}, applier, nil)
	if err == nil {
		t.Fatal("expected verify error")
	}
	if rel.Status != types.ReleaseStatusFailed {
		t.Errorf("status: want failed, got %q", rel.Status)
	}
	want := []string{
		"apply:secret/default/creds", "apply:service/default/web",
		"revert:service/default/web", "revert:secret/default/creds",
	}
	if strings.Join(applier.events, ",") != strings.Join(want, ",") {
		t.Errorf("event order:\n got %v\nwant %v", applier.events, want)
	}
}

// An atomic prune failure reverts the whole revision — applies and any prunes
// that already ran — and restores the previous revision's owned set on the
// failed record (live state is back to the previous revision's truth).
func TestReconcile_Atomic_PruneFailureRevertsAll(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	prevOwns := []types.OwnerRef{a, b}
	recs.rels["default/rel"] = &types.Release{
		Name: "rel", Namespace: "default", Revision: 1,
		Status: types.ReleaseStatusDeployed, Owns: prevOwns,
	}
	applier := &fakeApplier{failPruneKey: b.Key()} // b dropped from desired → prune fails

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Atomic: true, Resources: desired(a),
	}, recs, fakeLive{}, applier, nil)
	if err == nil {
		t.Fatal("expected prune error")
	}
	if rel.Status != types.ReleaseStatusFailed {
		t.Errorf("status: want failed, got %q", rel.Status)
	}
	want := []string{
		"apply:service/default/a", "verify",
		"revert:service/default/b", "revert:service/default/a",
	}
	if strings.Join(applier.events, ",") != strings.Join(want, ",") {
		t.Errorf("event order:\n got %v\nwant %v", applier.events, want)
	}
	// The failed record's owned set reflects restored reality: the previous
	// revision's resources (including b, which the failed prune would have
	// removed from Owns).
	if len(rel.Owns) != len(prevOwns) {
		t.Errorf("owns after rollback: want %d (previous revision's), got %v", len(prevOwns), rel.Owns)
	}
}

// A failing revert doesn't strand the rest of the rollback: remaining changes
// still revert, and the error carries both the cause and the revert failure.
func TestReconcile_Atomic_RevertFailureAggregates(t *testing.T) {
	creds, web := secretRef("default", "creds"), svcRef("default", "web")
	applier := &fakeApplier{failVerify: true, failRevertKey: web.Key()}

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Atomic: true,
		Resources: desired(web, creds),
	}, newFakeRecords(), fakeLive{}, applier, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if rel.Status != types.ReleaseStatusFailed {
		t.Errorf("status: want failed, got %q", rel.Status)
	}
	// The secret still reverted despite the service revert failing.
	if len(applier.reverted) != 1 || applier.reverted[0].Key() != creds.Key() {
		t.Errorf("secret should still revert, got %v", applier.reverted)
	}
	for _, fragment := range []string{"unhealthy", "rollback incomplete", web.Key()} {
		if !strings.Contains(err.Error(), fragment) {
			t.Errorf("error should contain %q, got: %v", fragment, err)
		}
	}
}

// Without Atomic, a failure reverts nothing (today's leave-as-failed default).
func TestReconcile_NonAtomic_DoesNotRevert(t *testing.T) {
	web := svcRef("default", "web")
	applier := &fakeApplier{failVerify: true}

	rel, _, err := Reconcile(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(web),
	}, newFakeRecords(), fakeLive{}, applier, nil)
	if err == nil {
		t.Fatal("expected verify error")
	}
	if rel.Status != types.ReleaseStatusFailed {
		t.Errorf("status: want failed, got %q", rel.Status)
	}
	if len(applier.reverted) != 0 {
		t.Errorf("non-atomic failure must not revert, got %v", applier.reverted)
	}
}

// movingRecords is a store where another writer lands between each read and
// the next write.
type movingRecords struct{ *fakeRecords }

func (m movingRecords) Get(ctx context.Context, ns, name string) (*types.Release, bool, error) {
	rel, found, err := m.fakeRecords.Get(ctx, ns, name)
	if found {
		cp := *rel
		rel = &cp
		m.rels[ns+"/"+name].Revision++
	}
	return rel, found, err
}

func TestPrepare_RefusesARecordThatMovedSincePlanning(t *testing.T) {
	a := svcRef("default", "web")
	recs := newFakeRecords()
	recs.rels["default/rel"] = &types.Release{Name: "rel", Namespace: "default", Revision: 3}

	_, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, movingRecords{recs}, fakeLive{}, nil)
	if !errors.Is(err, ErrReleaseConflict) {
		t.Fatalf("want ErrReleaseConflict, got %v", err)
	}
	if got := recs.rels["default/rel"].Revision; got != 4 {
		t.Errorf("the other writer's revision 4 stands, got %d", got)
	}
}

func TestExecute_RefusesToOverwriteANewerRevision(t *testing.T) {
	a := svcRef("default", "web")
	recs := newFakeRecords()
	prep, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a),
	}, recs, fakeLive{}, nil)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	recs.rels["default/rel"] = &types.Release{Name: "rel", Namespace: "default", Revision: 2, Status: types.ReleaseStatusPending}

	if _, err := prep.Execute(context.Background(), &fakeApplier{}); !errors.Is(err, ErrReleaseConflict) {
		t.Fatalf("want ErrReleaseConflict, got %v", err)
	}
	if got := recs.rels["default/rel"]; got.Revision != 2 || got.Status != types.ReleaseStatusPending {
		t.Errorf("revision 2's record must stand, got %+v", got)
	}
}

// ctxApplier fails Apply, Prune and Verify once its context has ended, as a
// real orchestrator call may. Revert ignores it, as the real one's store
// writes do, so a test sees whether revertChanges itself stops.
type ctxApplier struct{ reverted []types.OwnerRef }

func (a *ctxApplier) Apply(ctx context.Context, _ PlannedChange) error  { return ctx.Err() }
func (a *ctxApplier) Prune(ctx context.Context, _ types.OwnerRef) error { return ctx.Err() }
func (a *ctxApplier) Verify(ctx context.Context, _ []types.OwnerRef) error {
	return ctx.Err()
}
func (a *ctxApplier) Revert(_ context.Context, ref types.OwnerRef) error {
	a.reverted = append(a.reverted, ref)
	return nil
}

// A cast that fails because its deadline passed is the one that most needs
// its rollback, so the rollback must not run on that dead context.
func TestExecute_AtomicRollbackOutlivesTheCastDeadline(t *testing.T) {
	a := svcRef("default", "web")
	recs := newFakeRecords()
	prep, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a), Atomic: true,
	}, recs, fakeLive{}, nil)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	applier := &ctxApplier{}
	if _, err := prep.Execute(ctx, applier); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("want a rolled-back failure, got %v", err)
	}
	if len(applier.reverted) != 1 {
		t.Errorf("want the change reverted, got %v", applier.reverted)
	}
	if got := recs.rels["default/rel"]; got.Status != types.ReleaseStatusFailed {
		t.Errorf("want the record failed, got %q", got.Status)
	}
}

// Cleanup ends a fixed time after the cast's deadline, not after the cast
// noticed it. A cast stuck past that has lost its release lock, and its
// rollback would undo whatever took the lock over.
func TestExecute_CleanupEndsAfterTheCastsDeadline(t *testing.T) {
	a := svcRef("default", "web")
	recs := newFakeRecords()
	prep, err := Prepare(context.Background(), ReleaseSpec{
		Name: "rel", Namespace: "default", Resources: desired(a), Atomic: true,
	}, recs, fakeLive{}, nil)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-CleanupTimeout-time.Second))
	defer cancel()
	applier := &ctxApplier{}
	if _, err := prep.Execute(ctx, applier); err == nil || !strings.Contains(err.Error(), "rollback incomplete") {
		t.Fatalf("want an incomplete rollback, got %v", err)
	}
	if len(applier.reverted) != 0 {
		t.Errorf("nothing may be reverted past the cleanup window, got %v", applier.reverted)
	}
}

// A cast that stops before finishing its prunes still owns what it was going
// to prune. Left out of the record, those resources would keep running with
// no later cast or uninstall to remove them.
func TestReconcile_AnUnfinishedCastStillOwnsWhatItHadToPrune(t *testing.T) {
	a, b, c := svcRef("default", "a"), svcRef("default", "b"), svcRef("default", "c")
	for _, tc := range []struct {
		name    string
		atomic  bool
		crash   bool
		applier fakeApplier
	}{
		{name: "apply fails", applier: fakeApplier{failApplyKey: a.Key()}},
		{name: "verify fails", applier: fakeApplier{failVerify: true}},
		{name: "a prune fails", applier: fakeApplier{failPruneKey: b.Key()}},
		{name: "rollback incomplete", atomic: true, applier: fakeApplier{failVerify: true, failRevertKey: a.Key()}},
		{name: "rollback of a prune incomplete", atomic: true, applier: fakeApplier{failPruneKey: c.Key(), failRevertKey: b.Key()}},
		{name: "runed dies after planning", crash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			recs := newFakeRecords()
			recs.rels["default/rel"] = &types.Release{Name: "rel", Namespace: "default", Revision: 1,
				Status: types.ReleaseStatusDeployed, Owns: []types.OwnerRef{a, b, c}}
			ours := LiveState{Exists: true, OwnedBy: &types.OwnedBy{Release: "rel", Namespace: "default"}}
			live := fakeLive{a.Key(): ours, b.Key(): ours, c.Key(): ours}
			spec := ReleaseSpec{Name: "rel", Namespace: "default", Resources: desired(a), Atomic: tc.atomic}

			prep, err := Prepare(ctx, spec, recs, live, nil)
			require.NoError(t, err)
			if !tc.crash {
				_, err = prep.Execute(ctx, &tc.applier)
				require.Error(t, err)
			}
			rec := recs.rels["default/rel"]
			require.Equal(t, []types.OwnerRef{a}, rec.Owns)
			require.ElementsMatch(t, []types.OwnerRef{b, c}, rec.PendingPrune)

			// The next cast finishes the prunes, and only then lets go.
			spec.Atomic = false
			next := &fakeApplier{}
			rel, _, err := Reconcile(ctx, spec, recs, live, next, nil)
			require.NoError(t, err)
			require.ElementsMatch(t, []types.OwnerRef{b, c}, next.pruned)
			require.Equal(t, []types.OwnerRef{a}, rel.Owns)
			require.Empty(t, rel.PendingPrune)
		})
	}
}

// A rollback compares what it renders with the record saved when the cast
// started, so a resource that the cast drops must not be in Owns there.
func TestPrepare_RecordsOnlyWhatTheRevisionDeploys(t *testing.T) {
	a, b := svcRef("default", "a"), svcRef("default", "b")
	recs := newFakeRecords()
	recs.rels["default/rel"] = &types.Release{Name: "rel", Namespace: "default", Revision: 1,
		Status: types.ReleaseStatusDeployed, Owns: []types.OwnerRef{a, b}}
	ours := LiveState{Exists: true, OwnedBy: &types.OwnedBy{Release: "rel", Namespace: "default"}}
	spec := ReleaseSpec{Name: "rel", Namespace: "default", Resources: desired(a)}

	prep, err := Prepare(context.Background(), spec, recs, fakeLive{a.Key(): ours, b.Key(): ours}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := prep.Plan.Counts()[ActionPrune]; n != 1 {
		t.Fatalf("plan prunes %d resources, want b pruned", n)
	}
	if got := recs.rels["default/rel"]; got.Revision != 2 || len(got.Owns) != 1 || got.Owns[0] != a {
		t.Errorf("revision %d records %v, want revision 2 with only %v", got.Revision, got.Owns, a)
	}
}

func TestPrepare_AppliesOnlyTheExpectedPlan(t *testing.T) {
	a, b, c := svcRef("default", "a"), svcRef("default", "b"), svcRef("default", "c")
	created := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	update, prune := PlannedChange{Ref: a, Action: ActionUpdate}, PlannedChange{Ref: b, Action: ActionPrune}
	for name, tc := range map[string]struct {
		revision int
		changes  []PlannedChange
		recast   time.Duration // how much later a purged release was cast again
		ok       bool
	}{
		"purged, cast again": {revision: 3, changes: []PlannedChange{update, prune}, recast: time.Second},
		"same plan":          {revision: 3, changes: []PlannedChange{update, prune}, ok: true},
		"newer revision":     {revision: 2, changes: []PlannedChange{update, prune}},
		"one prune more":     {revision: 3, changes: []PlannedChange{update}},
		"another prune":      {revision: 3, changes: []PlannedChange{update, {Ref: c, Action: ActionPrune}}},
		"update, not create": {revision: 3, changes: []PlannedChange{{Ref: a, Action: ActionCreate}, prune}},
		"nothing expected":   {},
		"another owner":      {revision: 3, changes: []PlannedChange{{Ref: a, Action: ActionUpdate, Owner: "default/other"}, prune}},
	} {
		t.Run(name, func(t *testing.T) {
			recs := newFakeRecords()
			recs.rels["default/rel"] = &types.Release{
				Name: "rel", Namespace: "default", Revision: 3, Status: types.ReleaseStatusDeployed, Owns: []types.OwnerRef{a, b},
				CreatedAt: created.Add(tc.recast + time.Millisecond),
			}
			ours := LiveState{Exists: true, OwnedBy: &types.OwnedBy{Release: "rel", Namespace: "default", Manager: types.ManagerRuneset}}
			_, err := Prepare(context.Background(), ReleaseSpec{
				Name: "rel", Namespace: "default", Resources: desired(a),
				Expected: &Plan{Revision: tc.revision, CreatedAt: created, Changes: tc.changes},
			}, recs, fakeLive{a.Key(): ours, b.Key(): ours}, nil)
			want, revision := ErrPlanChanged, 3
			if tc.ok {
				want, revision = nil, 4
			}
			if !errors.Is(err, want) {
				t.Errorf("got error %v, want %v", err, want)
			}
			if got := recs.rels["default/rel"].Revision; got != revision {
				t.Errorf("the record is at revision %d, want %d", got, revision)
			}
		})
	}
}

// A cast that prunes nothing new still carries what earlier ones left, also
// when its atomic rollback puts the record back.
func TestReconcile_PendingPrunesCarryOver(t *testing.T) {
	a, b, c := svcRef("default", "a"), svcRef("default", "b"), svcRef("default", "c")
	ours := LiveState{Exists: true, OwnedBy: &types.OwnedBy{Release: "rel", Namespace: "default"}}
	live := fakeLive{a.Key(): ours, b.Key(): ours, c.Key(): ours}
	for _, atomic := range []bool{false, true} {
		recs := newFakeRecords()
		recs.rels["default/rel"] = &types.Release{Name: "rel", Namespace: "default", Revision: 2,
			Status: types.ReleaseStatusFailed, Owns: []types.OwnerRef{a}, PendingPrune: []types.OwnerRef{b, c}}
		spec := ReleaseSpec{Name: "rel", Namespace: "default", Atomic: atomic}

		spec.Resources = desired(a)
		_, _, err := Reconcile(context.Background(), spec, recs, live, &fakeApplier{failVerify: true}, nil)
		require.Error(t, err)
		require.Equal(t, []types.OwnerRef{a}, recs.rels["default/rel"].Owns)
		require.ElementsMatch(t, []types.OwnerRef{b, c}, recs.rels["default/rel"].PendingPrune)

		// One that the next cast wants again isn't pruned.
		spec.Resources = desired(a, b)
		next := &fakeApplier{}
		rel, _, err := Reconcile(context.Background(), spec, recs, live, next, nil)
		require.NoError(t, err)
		require.Equal(t, []types.OwnerRef{c}, next.pruned)
		require.ElementsMatch(t, []types.OwnerRef{a, b}, rel.Owns)
		require.Empty(t, rel.PendingPrune)
	}
}

// Writing a configmap never waits, so the cast itself has to look.
func TestExecute_StopsBeforeTheNextChangeOnceCancelled(t *testing.T) {
	stale := svcRef("default", "stale")
	for _, at := range []string{"apply", "verify"} {
		ctx, cancel := context.WithCancelCause(context.Background())
		recs := newFakeRecords()
		recs.rels["default/rel"] = &types.Release{Name: "rel", Namespace: "default", Revision: 1, Owns: []types.OwnerRef{stale}}
		applier := &cancelsAt{at: at, cancel: func() { cancel(ErrCancelled) }}
		rel, _, err := Reconcile(ctx, ReleaseSpec{
			Name: "rel", Namespace: "default", Atomic: true,
			Resources: desired(secretRef("default", "a"), svcRef("default", "web")),
		}, recs, fakeLive{stale.Key(): {Exists: true, OwnedBy: &types.OwnedBy{Release: "rel", Namespace: "default", Revision: 1}}}, applier, nil)
		require.ErrorIs(t, err, ErrCancelled)
		require.Equal(t, types.ReleaseStatusFailed, rel.Status)
		require.Empty(t, applier.pruned)
		require.Len(t, applier.reverted, map[string]int{"apply": 1, "verify": 2}[at])
	}
}

type cancelsAt struct {
	fakeApplier
	at     string
	cancel func()
}

func (a *cancelsAt) Apply(ctx context.Context, c PlannedChange) error {
	if a.at == "apply" {
		a.cancel()
	}
	return a.fakeApplier.Apply(ctx, c)
}

func (a *cancelsAt) Verify(ctx context.Context, refs []types.OwnerRef) error {
	if a.at == "verify" {
		a.cancel()
	}
	return a.fakeApplier.Verify(ctx, refs)
}

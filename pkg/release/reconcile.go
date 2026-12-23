package release

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/types"
)

// ErrConflicts is returned when a plan cannot be applied because it contains
// unresolved ownership conflicts (resource owned elsewhere, no --adopt).
var ErrConflicts = errors.New("release plan has unresolved conflicts; pass --adopt or resolve ownership")

// ErrVolumeInUse is returned when a plan drops a volume that a service
// still mounts.
var ErrVolumeInUse = errors.New("the cast would drop a volume that is still needed")

// ErrDetachWouldPrune is returned when --detach is requested for a plan that
// would delete resources (Decision C3: detach is create/update-only).
var ErrDetachWouldPrune = errors.New("--detach is not allowed for a plan that prunes resources")

// ErrPlanChanged is returned when a cast would no longer do what the caller
// was shown.
var ErrPlanChanged = errors.New("the plan has changed since it was made")

// ErrEndsKeep is returned for a cast that would stop keeping volumes that someone
// chose to keep, if the caller hasn't agreed to that.
var ErrEndsKeep = errors.New("this cast would use volumes that are kept on purpose, and end that")

// ErrMoves is returned for a cast that would move resources to another namespace,
// if the caller hasn't agreed to that.
var ErrMoves = errors.New("this would move resources to another namespace, nothing was applied")

// ErrReleaseConflict is returned when the stored release record is not at the
// revision a write expected: another writer changed it since it was read.
var ErrReleaseConflict = errors.New("release record changed concurrently")

// ReleaseSpec is the rendered, ready-to-apply description of a release. It is
// produced client-side (resolve → render → lint) and executed by the
// server-side reconciler. Resource payloads are carried by the Applier
// implementation, keyed by ref; this spec holds identity, provenance, and the
// desired ref set.
type ReleaseSpec struct {
	Name      string
	Namespace string
	// Operation identifies this cast on the release record. Prepare mints one
	// when it is empty; a caller sets it to check later that it still holds
	// the record.
	Operation      string
	Source         types.ReleaseSource
	Manifest       types.RunesetManifest
	Values         map[string]interface{}
	RenderedDigest string
	// RollbackOf is the revision this cast restores, or 0.
	RollbackOf int
	Resources  []DesiredResource
	// Mounts says which volumes each service mounts, by the service's key. Only
	// planning needs it: a cast has the services themselves.
	Mounts  map[string]Mounted
	Options Options

	// Expected is the plan the caller was shown, or nil. Prepare returns
	// ErrPlanChanged if its own plan is not the same.
	Expected *Plan
	// EndKeep agrees to all of the plan's EndsKeep. Expected agrees to those that
	// it has.
	EndKeep bool
	// Move agrees that resources move to another namespace.
	Move bool
	// FileNamespaces says that each resource is in the namespace its file names.
	// Clients that ignore those don't set it.
	FileNamespaces bool

	// Detach requests create/update-only async completion (Decision C3). A
	// detach spec whose plan prunes is rejected with ErrDetachWouldPrune.
	Detach bool

	// Atomic opts into rollback-on-failure (Decision D3, Helm parity): if any
	// apply, verify, or prune step fails, every change this revision already
	// made is reverted — creates deleted, updates and prunes restored from
	// their pre-cast state — so the cast lands fully applied or not at all.
	// The release is still recorded `failed` (the rollback is noted in the
	// cause); the default (false) keeps today's leave-as-failed behavior.
	Atomic bool
}

// Mounted is the volumes that a service mounts: those it claims by name, and
// those that its replicas have from a claimTemplate.
type Mounted struct{ Claimed, Made []types.OwnerRef }

// Mounts says which volumes each of services mounts, by the service's key.
func Mounts(services map[string]*types.Service) map[string]Mounted {
	out := map[string]Mounted{}
	for key, svc := range services {
		if svc != nil {
			claimed, made := svc.MountedVolumes()
			out[key] = Mounted{Claimed: claimed, Made: made}
		}
	}
	return out
}

// Applier executes individual plan actions against the cluster. Implemented
// server-side against the orchestrator + repos; faked in tests.
type Applier interface {
	// Apply materializes a create / update / adopt / reference change.
	Apply(ctx context.Context, change PlannedChange) error
	// Prune deletes a no-longer-desired owned resource, honoring reclaim policy.
	Prune(ctx context.Context, ref types.OwnerRef) error
	// Verify blocks until the given owned resources are healthy (or errors).
	Verify(ctx context.Context, refs []types.OwnerRef) error
	// Revert restores a resource to the pre-image captured before this cast
	// first touched it (via Apply or Prune): a resource that did not exist is
	// deleted, one that did is restored to that prior state. Used only by
	// atomic rollback; must tolerate the change having half-applied or not
	// applied at all.
	Revert(ctx context.Context, ref types.OwnerRef) error
}

// ReleaseRecords is the persistence the reconciler needs (satisfied by
// ReleaseRepo). Get returns found=false when no record exists yet.
type ReleaseRecords interface {
	Get(ctx context.Context, namespace, name string) (rel *types.Release, found bool, err error)
	// Save writes rel only if the stored record is at revision expect, and
	// expect 0 means no record may exist. When expect is rel.Revision the
	// write continues rel's own operation, so the stored Operation must
	// match rel.Operation too. Otherwise it returns ErrReleaseConflict and
	// writes nothing.
	Save(ctx context.Context, rel *types.Release, expect int) error
}

// PreparedCast is the outcome of planning a cast and recording its pending
// intent: the pending release, the computed plan, and an Execute closure that
// performs apply → verify → prune-last → deployed against the cluster.
//
// Synchronous callers run Execute inline (see Reconcile). Detach callers (C3-a)
// return the pending release immediately and run Execute in the background with
// a detached context.
type PreparedCast struct {
	Release *types.Release
	Plan    *Plan
	// Execute applies the prepared change set and returns the final release
	// record (deployed, or failed with the cause). Safe to call from a
	// background goroutine with a detached context.
	Execute func(ctx context.Context, applier Applier) (*types.Release, error)
}

// Admit authorizes a plan before any of it is recorded or applied. It runs
// inside Prepare, ahead of the pending record, so a denied cast leaves no
// Pending release and no bumped revision behind.
type Admit func(ctx context.Context, plan *Plan) error

// agreedTo checks that plan does nothing that the caller of s would have to be
// asked about once more.
func (s *ReleaseSpec) agreedTo(plan *Plan) error {
	if s.Expected != nil && !plan.sameChanges(s.Expected) {
		return ErrPlanChanged
	}
	ends := plan.endsKeep()
	switch {
	case s.Expected != nil && slices.Equal(ends, s.Expected.endsKeep()):
		return nil
	case len(ends) > 0 && !s.EndKeep:
		return fmt.Errorf("%w: %s. Nothing was applied. Cast again to see the plan and be asked. "+
			"If rune doesn't ask, it is too old for that, so update it", ErrEndsKeep, strings.Join(ends, ", "))
	case s.Expected != nil:
		return ErrPlanChanged
	}
	return nil
}

// refuseMoves returns an error if plan moves resources and s doesn't allow that.
// The client checks this too, but an older one doesn't, and would move them itself.
func (s *ReleaseSpec) refuseMoves(plan *Plan) error {
	if s.Move {
		return nil
	}
	moves := plan.Moves(s.FileNamespaces)
	if len(moves) == 0 {
		return nil
	}
	return fmt.Errorf("%w:\n  - %s\nThe old ones would be deleted, and their data isn't moved.\n"+
		"If you didn't change the namespace, your rune is probably too old to read the one in the file: "+
		"update it to the server's version and cast again.\nTo move them, update rune and cast with --move", ErrMoves, strings.Join(moves, "\n  - "))
}

// NoteMoves notes on plan what refuseMoves would refuse. It's for the preview of
// a client that ignores the namespaces in files, as that doesn't check it either.
func (s *ReleaseSpec) NoteMoves(plan *Plan) {
	if s.Move || s.FileNamespaces {
		return
	}
	for i, from := range plan.movedFrom(false) {
		if len(from) > 0 {
			plan.Changes[i].Notes = append(plan.Changes[i].Notes, "this would move it here from "+strings.Join(from, " and ")+
				", which is refused without --move (rune has that since v0.0.1-dev.154)")
		}
	}
}

// Prepare runs the 3-way plan, validates it (admit when non-nil, the expected
// plan, conflicts, detach-prune, moves), and writes the pending release intent. It does NOT mutate the cluster — that is
// the returned PreparedCast.Execute closure's job. On a validation error it
// still returns a PreparedCast carrying the Plan (Release nil) so callers can
// surface it.
func Prepare(ctx context.Context, spec ReleaseSpec, recs ReleaseRecords, live LiveLookup, admit Admit) (*PreparedCast, error) {
	current, found, err := recs.Get(ctx, spec.Namespace, spec.Name)
	if err != nil {
		return nil, err
	}
	var prev *types.Release
	if found {
		prev = current
	}

	plan, err := BuildPlan(spec.Name, spec.Namespace, spec.Resources, prev, live, spec.Options)
	if err != nil {
		return nil, err
	}
	// Admit first: a conflict reason names the release that owns a
	// resource, and a denied caller must learn nothing about the plan.
	if admit != nil {
		if err := admit(ctx, plan); err != nil {
			return nil, err
		}
	}
	if err := spec.agreedTo(plan); err != nil {
		return &PreparedCast{Plan: plan}, err
	}
	for _, ch := range plan.Changes {
		if ch.Action == ActionPrune && ch.Conflict != nil {
			return &PreparedCast{Plan: plan}, fmt.Errorf("%w: %s: %s", ErrVolumeInUse, ch.Ref.Key(), ch.Conflict.Reason)
		}
	}
	if !plan.Applyable() {
		return &PreparedCast{Plan: plan}, ErrConflicts
	}
	if spec.Detach && plan.HasPrune() {
		return &PreparedCast{Plan: plan}, ErrDetachWouldPrune
	}
	if err := spec.refuseMoves(plan); err != nil {
		return &PreparedCast{Plan: plan}, err
	}

	revision, expect := 1, 0
	if prev != nil {
		revision, expect = prev.Revision+1, prev.Revision
	}
	owns, refs := partitionOwnership(plan)
	operation := spec.Operation
	if operation == "" {
		operation = uuid.New().String()
	}

	applies, prunes := splitForExecution(plan)
	var pending []types.OwnerRef
	for _, c := range prunes {
		pending = append(pending, c.Ref)
	}

	// Record intent up front so a crash — or the async detach handoff — is
	// recoverable.
	rel := &types.Release{
		Name:           spec.Name,
		Namespace:      spec.Namespace,
		Status:         types.ReleaseStatusPending,
		Revision:       revision,
		Operation:      operation,
		Source:         spec.Source,
		Manifest:       spec.Manifest,
		Values:         spec.Values,
		RenderedDigest: spec.RenderedDigest,
		RollbackOf:     spec.RollbackOf,
		Owns:           owns,
		PendingPrune:   pending,
		References:     refs,
	}
	if found && current.ID != "" {
		rel.ID = current.ID
	}
	if err := recs.Save(ctx, rel, expect); err != nil {
		return &PreparedCast{Plan: plan}, err
	}

	exec := &execution{
		spec: spec, recs: recs, rel: rel, prev: prev, owns: owns,
		applies: applies, prunes: prunes,
	}

	return &PreparedCast{Release: rel, Plan: plan, Execute: exec.run}, nil
}

// ErrCancelled is the cause to cancel a cast's context with when someone asked
// for it. The cast then fails with it.
var ErrCancelled = errors.New("cancelled by `rune release cancel`")

func cancelled(ctx context.Context) bool { return errors.Is(context.Cause(ctx), ErrCancelled) }

// ErrRollbackIncomplete is a failed atomic cast that left some of its changes.
var ErrRollbackIncomplete = errors.New("atomic rollback incomplete")

// execution is a prepared cast's apply → verify → prune-last run.
type execution struct {
	spec    ReleaseSpec
	recs    ReleaseRecords
	rel     *types.Release
	prev    *types.Release
	owns    []types.OwnerRef
	applies []PlannedChange
	prunes  []PlannedChange
}

func (e *execution) run(ctx context.Context, applier Applier) (*types.Release, error) {
	// done logs every change in execution order so atomic rollback can
	// revert in reverse. The failing change is included: it may have
	// half-applied, and Revert tolerates a change that never landed.
	var done []PlannedChange

	// Apply create/update/adopt/reference in dependency order.
	for _, change := range e.applies {
		if cancelled(ctx) {
			return e.fail(ctx, applier, done, ErrCancelled)
		}
		done = append(done, change)
		if err := applier.Apply(ctx, change); err != nil {
			return e.fail(ctx, applier, done, err)
		}
	}
	// Verify owned resources are healthy before any destructive step.
	if err := applier.Verify(ctx, e.owns); err != nil {
		return e.fail(ctx, applier, done, err)
	}
	// Prune last (never reached on a failed apply/verify).
	for _, change := range e.prunes {
		if cancelled(ctx) {
			return e.fail(ctx, applier, done, ErrCancelled)
		}
		done = append(done, change)
		if err := applier.Prune(ctx, change.Ref); err != nil {
			return e.fail(ctx, applier, done, err)
		}
	}
	e.rel.PendingPrune = nil
	e.rel.Status = types.ReleaseStatusDeployed
	if err := e.recs.Save(ctx, e.rel, e.rel.Revision); err != nil {
		return e.rel, err
	}
	return e.rel, nil
}

// CleanupTimeout bounds a failed cast's cleanup: the rollback and the failed
// record. It runs past the cast's own deadline, since a cast that timed out
// is exactly the one that needs it, but no further: a holder whose release
// lock has since been taken over must not roll back over the newer cast.
const CleanupTimeout = 2 * time.Minute

func (e *execution) fail(ctx context.Context, applier Applier, done []PlannedChange, cause error) (*types.Release, error) {
	if cancelled(ctx) {
		cause = ErrCancelled // cause only says which step noticed it
	}
	end := time.Now().Add(CleanupTimeout)
	if d, ok := ctx.Deadline(); ok {
		end = d.Add(CleanupTimeout)
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), end)
	defer cancel()
	if e.spec.Atomic {
		if rerr := revertChanges(ctx, applier, done); rerr != nil {
			cause = errors.Join(cause,
				fmt.Errorf("%w: %w", ErrRollbackIncomplete, rerr))
		} else {
			// Live state is back to the previous revision's; make the
			// failed record's owned set reflect that reality.
			if e.prev != nil {
				e.rel.Owns, e.rel.References = e.prev.Owns, e.prev.References
				e.rel.PendingPrune = e.prev.PendingPrune
			} else {
				e.rel.Owns, e.rel.References, e.rel.PendingPrune = nil, nil, nil
			}
			cause = fmt.Errorf("%w (atomic: this revision's changes were rolled back)", cause)
		}
	}
	return failRelease(ctx, e.recs, e.rel, cause)
}

// Reconcile executes a release spec end to end (synchronous):
//
//	plan → write pending intent → apply (ordered) → verify → prune-last → deployed
//
// It is Prepare followed by Execute. On apply/verify failure it records the
// release as failed and returns; nothing is pruned (Decision D3). With
// spec.Atomic, the failure path additionally reverts every change this revision
// made before recording `failed`. Detach callers use Prepare + a background
// Execute instead (see releasectl.Controller.Cast).
func Reconcile(ctx context.Context, spec ReleaseSpec, recs ReleaseRecords, live LiveLookup, applier Applier, admit Admit) (*types.Release, *Plan, error) {
	prep, err := Prepare(ctx, spec, recs, live, admit)
	if err != nil {
		if prep != nil {
			return nil, prep.Plan, err
		}
		return nil, nil, err
	}
	rel, err := prep.Execute(ctx, applier)
	if err != nil {
		return rel, nil, err
	}
	return rel, prep.Plan, nil
}

// failRelease marks the release failed (best-effort persist) and returns the
// record plus the original cause.
func failRelease(ctx context.Context, recs ReleaseRecords, rel *types.Release, cause error) (*types.Release, error) {
	rel.Status = types.ReleaseStatusFailed
	_ = recs.Save(ctx, rel, rel.Revision)
	return rel, cause
}

// revertChanges undoes executed changes in reverse execution order (atomic
// rollback). References are skipped (Apply never materializes them). Revert is
// best-effort across the set: a failed revert doesn't strand the rest; all
// failures are aggregated so the operator sees exactly what was left behind.
func revertChanges(ctx context.Context, applier Applier, done []PlannedChange) error {
	var errs []error
	for i := len(done) - 1; i >= 0; i-- {
		if done[i].Action == ActionReference {
			continue
		}
		// Past the cleanup window the release may belong to whoever took the
		// lock over; leave the rest for them.
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("revert %s: %w", done[i].Ref.Key(), err))
			continue
		}
		if err := applier.Revert(ctx, done[i].Ref); err != nil {
			errs = append(errs, fmt.Errorf("revert %s: %w", done[i].Ref.Key(), err))
		}
	}
	return errors.Join(errs...)
}

// partitionOwnership splits a plan's resources into owned (create/update/adopt)
// vs referenced (shared cluster kinds). Prunes are excluded from both.
func partitionOwnership(p *Plan) (owns, refs []types.OwnerRef) {
	for i := range p.Changes {
		switch p.Changes[i].Action {
		case ActionCreate, ActionUpdate, ActionAdopt:
			owns = append(owns, p.Changes[i].Ref)
		case ActionReference:
			refs = append(refs, p.Changes[i].Ref)
		}
	}
	return owns, refs
}

// splitForExecution separates apply-phase changes from prune-phase changes and
// orders each deterministically: applies in dependency order (namespace →
// storageclass → volume → configmap → secret → service), prunes in reverse.
func splitForExecution(p *Plan) (applies, prunes []PlannedChange) {
	for i := range p.Changes {
		if p.Changes[i].Action == ActionPrune {
			prunes = append(prunes, p.Changes[i])
		} else {
			applies = append(applies, p.Changes[i])
		}
	}
	sort.SliceStable(applies, func(i, j int) bool {
		ri, rj := applyRank(applies[i].Ref.ResourceType), applyRank(applies[j].Ref.ResourceType)
		if ri != rj {
			return ri < rj
		}
		return applies[i].Ref.Key() < applies[j].Ref.Key()
	})
	sort.SliceStable(prunes, func(i, j int) bool {
		ri, rj := applyRank(prunes[i].Ref.ResourceType), applyRank(prunes[j].Ref.ResourceType)
		if ri != rj {
			return ri > rj // reverse dependency order for deletion
		}
		return prunes[i].Ref.Key() < prunes[j].Ref.Key()
	})
	return applies, prunes
}

// applyRank gives the dependency rank for ordering applies (lower = earlier).
func applyRank(rt types.ResourceType) int {
	switch rt {
	case types.ResourceTypeNamespace:
		return 0
	case types.ResourceTypeStorageClass:
		return 1
	case types.ResourceTypeVolume:
		return 2
	case types.ResourceTypeConfigmap:
		return 3
	case types.ResourceTypeSecret:
		return 4
	case types.ResourceTypeService:
		return 5
	default:
		return 6
	}
}

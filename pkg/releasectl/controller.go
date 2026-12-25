// Package releasectl is the server-side executor for stateful runeset releases.
// It wires the pure planning/reconcile core (pkg/release) to the real cluster:
// the orchestrator for services and the store repos for secrets, configmaps and
// volumes. This is the body behind the future ReleaseService.Cast RPC (C1).
//
// Design: _docs/plugins/RUNESET_STATEFUL_RELEASES.md, CAST_REFACTOR_PLAN.md.
package releasectl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// Payloads carries the rendered resource objects for a cast, keyed by
// OwnerRef.Key(). The CLI renders the castfile set into these before calling
// Cast; the executor stamps ownership and applies them.
type Payloads struct {
	Services   map[string]*types.Service
	Secrets    map[string]*types.Secret
	Configmaps map[string]*types.Configmap
	Volumes    map[string]*types.Volume
}

// Controller executes release specs against the cluster.
type Controller struct {
	orch     orchestrator.Orchestrator
	store    store.Store
	secrets  *repos.SecretRepo
	configs  *repos.ConfigmapRepo
	volumes  *repos.VolumeRepo
	classes  *repos.StorageClassRepo
	releases *repos.ReleaseRepo
	log      log.Logger

	// verifyTimeout bounds how long Verify waits for owned services to become
	// Running (aggregate, per release — fixes today's per-service N×timeout).
	verifyTimeout time.Duration

	// teardownWait bounds how long a cast waits for a service that is being
	// deleted to go before creating it again.
	teardownWait time.Duration
	teardownPoll time.Duration

	// castTimeout bounds a whole cast or uninstall, so a hung one cannot
	// hold its release's lock forever. The holder keeps the lock castGrace
	// longer: a timed-out cast still records itself failed, and an atomic
	// one still rolls back.
	castTimeout time.Duration
	castGrace   time.Duration
	// admitWait is how long a cancel waits for a cast to be admitted.
	admitWait time.Duration
	locks     releaseLocks

	// admission gates payload-shaped authorization (services.privileged).
	// The orchestrator enforces the same gate, but a release must be
	// admitted BEFORE anything is applied — otherwise a denial lands
	// mid-apply and has to be rolled back, and on the --detach path it
	// lands in a background goroutine nobody is watching. Nil disables.
	admission *authz.Gate

	// validateVolume runs in the admit hook, after the verb checks: its
	// errors describe storage classes and the hostPath allowlist, which a
	// denied caller must not learn.
	validateVolume func(context.Context, *types.Volume) error

	preserveLocal bool
}

// SetAdmission installs the payload-admission gate. Wired by the API
// server when authentication is on; nil leaves admission off.
func (c *Controller) SetAdmission(gate *authz.Gate) { c.admission = gate }

// SetVolumeValidator installs the checks CreateVolume applies, such as the
// local-host hostPath allowlist, for a cast's volume payloads. Nil skips them.
func (c *Controller) SetVolumeValidator(validate func(context.Context, *types.Volume) error) {
	c.validateVolume = validate
}

// admit checks every service payload in the release against the
// admission gate, using the caller's context — the only place in the
// cast path where the authenticated subject is guaranteed present.
func (c *Controller) admit(ctx context.Context, p Payloads) error {
	for _, key := range sortedServiceKeys(p.Services) {
		if err := c.admission.AdmitService(ctx, p.Services[key]); err != nil {
			return err
		}
	}
	for _, key := range slices.Sorted(maps.Keys(p.Volumes)) {
		if err := c.admission.AdmitVolume(ctx, p.Volumes[key]); err != nil {
			return err
		}
	}
	return nil
}

// admitPlan checks every planned change against the verb its direct RPC
// would need, in the change's own namespace. Prepare calls it before the
// pending record is written, with the caller's context, so the --detach
// path is denied synchronously too.
func (c *Controller) admitPlan(ctx context.Context, plan *release.Plan) error {
	return c.admission.AdmitReleaseChanges(ctx, plan.Touched())
}

// sortedServiceKeys gives admission a deterministic order so a release
// with several offending services always reports the same one.
func sortedServiceKeys(m map[string]*types.Service) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// NewController builds a Controller from the orchestrator and store.
func NewController(orch orchestrator.Orchestrator, st store.Store, logger log.Logger) *Controller {
	return &Controller{
		orch:     orch,
		store:    st,
		secrets:  repos.NewSecretRepo(st),
		configs:  repos.NewConfigRepo(st),
		volumes:  repos.NewVolumeRepo(st),
		classes:  repos.NewStorageClassRepo(st),
		releases: repos.NewReleaseRepo(st),
		log:      logger.WithComponent("release-controller"),
		// Must exceed the update stall deadline (types.UpdateStallSeconds,
		// 600s): a rolling update is slower than the old take-everything-down
		// deploy, and at 5 minutes `--atomic` would time out and revert a
		// merely-slow update before stall detection ever declared one
		// (RUNE-042 §8.3). 15m leaves margin for a slow image pull on top.
		verifyTimeout: 15 * time.Minute,
		// Uninstall returns once teardown has started, so uninstall-then-cast
		// lands here routinely; instance cleanup takes seconds.
		teardownWait: 60 * time.Second,
		teardownPoll: time.Second,
		// Verify's own bound plus time for the applies before it and the
		// prunes after.
		castTimeout: 20 * time.Minute,
		castGrace:   release.CleanupTimeout,
		admitWait:   30 * time.Second,
	}
}

// Cast runs a full reconcile for the given spec + rendered payloads. A
// successful cast's plan carries notes for updates the running state will
// not pick up, which are read before anything is applied, and for init steps
// that Rune skipped to protect a volume's data. A failed cast
// gets none: its plan goes back to a caller who may just have been denied,
// and the notes describe stored state.
func (c *Controller) Cast(ctx context.Context, spec release.ReleaseSpec, p Payloads) (*types.Release, *release.Plan, error) {
	notes := c.serviceNotes(ctx, p)
	mounts, err := c.keptMounts(ctx, p.Services)
	if err != nil {
		return nil, nil, err
	}
	kept := c.keptNotes(ctx, refsOf(p.Volumes), mounts)
	started := time.Now()
	rel, plan, err := c.cast(ctx, spec, p)
	if err == nil {
		c.addSkippedInitSteps(ctx, notes, p, started)
		for key, n := range kept {
			notes[key] = append(n, notes[key]...)
		}
		annotatePlan(plan, notes)
		c.noteKeptPrunes(ctx, plan)
		noteReturned(plan)
	}
	return rel, plan, err
}

// admitter admits the plan, then refuses a cast that would change the
// storage class of a volume whose provisioning has started. It runs before
// anything is recorded or applied, and after the verb checks, so a denied
// caller learns nothing about a volume's class.
func (c *Controller) admitter(p Payloads) release.Admit {
	return func(ctx context.Context, plan *release.Plan) error {
		if err := c.admitPlan(ctx, plan); err != nil {
			return err
		}
		mounts, err := c.keptMounts(ctx, p.Services)
		if err != nil {
			return err
		}
		if err := c.findEndsKeep(ctx, plan, mounts, func(types.OwnerRef) bool { return true }); err != nil {
			return err
		}
		if err := c.admitEndsKeep(ctx, plan); err != nil {
			return err
		}
		// Refuse up front if this cast would delete a secret this release owns
		// while the master key is unusable — with a wrong key it would delete one
		// the right key could still open, with a missing key it would leave the
		// release changed but the secret stranded. The gate blocks writes, not
		// deletes, so this is checked here, before anything is applied.
		if blocked, err := c.secretPrunesBlocked(ctx, plan); err != nil {
			return err
		} else if len(blocked) > 0 {
			return fmt.Errorf("refusing to cast: it would delete secret(s) %s while the secret master key is unusable (%s); restore the key, or delete those secrets by name first",
				strings.Join(blocked, ", "), c.secrets.KeyBlockedReason())
		}
		if err := c.findOtherUsers(ctx, plan); err != nil {
			return err
		}
		// Only the plan's own changes, each already admitted: a payload the
		// plan does not name must not make this read another namespace.
		for _, ch := range plan.Changes {
			if ch.Action == release.ActionPrune {
				continue
			}
			if ch.Ref.ResourceType == types.ResourceTypeService {
				if err := c.checkReservedLabels(ctx, p.Services[ch.Ref.Key()]); err != nil {
					return err
				}
				continue
			}
			if ch.Ref.ResourceType != types.ResourceTypeVolume {
				continue
			}
			v := p.Volumes[ch.Ref.Key()]
			if v == nil {
				continue
			}
			if c.validateVolume != nil {
				if err := c.validateVolume(ctx, v); err != nil {
					return fmt.Errorf("%w %s: %v", ErrInvalidPayload, ch.Ref.Key(), err)
				}
			}
			stored, err := c.volumes.Get(ctx, v.Namespace, v.Name)
			if errors.Is(err, store.ErrNotFound) {
				continue // absent: the cast creates it
			}
			if err != nil {
				return err
			}
			if err := c.volumes.CheckStorageClassChange(ctx, stored, v); err != nil {
				return err
			}
		}
		return nil
	}
}

// checkReservedLabels refuses reserved labels the payload adds or changes
// against the stored service.
func (c *Controller) checkReservedLabels(ctx context.Context, svc *types.Service) error {
	if svc == nil {
		return nil
	}
	var stored map[string]string
	cur, err := c.orch.GetService(ctx, svc.Namespace, svc.Name)
	switch {
	case err == nil:
		stored = cur.Labels
	case !isAbsent(err):
		return err
	}
	return types.CheckReservedLabels(stored, svc.Labels)
}

func (c *Controller) cast(ctx context.Context, spec release.ReleaseSpec, p Payloads) (_ *types.Release, _ *release.Plan, err error) {
	// Admit before planning: nothing in this release reaches the store
	// unless every payload passes.
	if err := c.admit(ctx, p); err != nil {
		return nil, nil, err
	}

	hold, unlock, err := c.locks.acquire(spec.Namespace, spec.Name, opCast, c.castTimeout+c.castGrace)
	if err != nil {
		return nil, nil, err
	}
	unlockOnReturn := true
	defer func() {
		if unlockOnReturn {
			hold.err = err
			unlock()
		}
	}()

	// Precompute the revision so the OwnedBy stamp matches the record Reconcile
	// will write (Reconcile derives the same value independently).
	revision := 1
	cur, found, err := (&records{repo: c.releases}).Get(ctx, spec.Namespace, spec.Name)
	if err != nil {
		return nil, nil, err
	}
	if found {
		revision = cur.Revision + 1
	}
	c.locks.setRevision(hold, revision)

	a := &applier{
		c:       c,
		p:       p,
		started: time.Now(),
		// Without its cancellation: --detach applies after the request
		// returns, and a recreate after a teardown wait is admitted then.
		admitCtx: context.WithoutCancel(ctx),
		stamp: types.OwnedBy{
			Release:   spec.Name,
			Namespace: spec.Namespace,
			Revision:  revision,
			Manager:   types.ManagerRuneset,
		},
	}
	spec.Operation = uuid.New().String()
	a.op = spec.Operation
	spec.Options.Uses = release.UsesOf(p.Services)
	recs := &records{repo: c.releases, cancelled: hold.ctx.Done()}
	live := &liveLookup{c: c}
	admit := c.cancellableOnce(hold, spec.Atomic, p)
	ctx, unbind := hold.bind(ctx)
	defer unbind()

	if !spec.Detach {
		ctx, cancel := context.WithDeadline(store.WaitForDisk(ctx, nil), hold.Started.Add(c.castTimeout))
		defer cancel()
		rel, plan, err := release.Reconcile(ctx, spec, recs, live, a, admit)
		if hold.recorded = rel != nil; !hold.recorded {
			err = orCancelled(ctx, err)
		}
		if err == nil {
			a.endKeep(ctx, plan)
			annotatePlan(plan, a.found)
		}
		return rel, plan, err
	}

	// Detach (C3-a): plan + record the pending intent synchronously, then hand
	// the apply→verify reconcile to a background goroutine with a DETACHED
	// context (the request ctx is cancelled once Cast returns), and return the
	// pending release immediately. Prepare already rejects a detach plan that
	// prunes (ErrDetachWouldPrune), so the background half is never destructive.
	prep, err := release.Prepare(ctx, spec, recs, live, admit)
	if err != nil {
		err = orCancelled(ctx, err)
		if prep != nil {
			return nil, prep.Plan, err
		}
		return nil, nil, err
	}
	hold.recorded = true
	// The request context dies with Cast, taking the authenticated subject
	// with it. admit() already ran synchronously above, over this exact
	// payload set, so mark the detached apply as an already-admitted system
	// write rather than letting the orchestrator gate deny it for having no
	// subject. The deadline counts from the cast's start, as the lock's does.
	background, unbindExec := hold.bind(context.Background())
	execCtx, cancel := context.WithDeadline(authz.WithSystem(store.WaitForDisk(background, nil)), hold.Started.Add(c.castTimeout))
	unlockOnReturn = false
	// The caller gets copies: Execute keeps writing the record it holds, and
	// reads the plan, to which the caller adds notes.
	pending := deepCopy(prep.Release)
	plan := *prep.Plan
	plan.Changes = slices.Clone(plan.Changes)
	go func() {
		defer unlock()
		defer unbindExec()
		defer cancel()
		if _, e := prep.Execute(execCtx, a); e != nil {
			hold.err = e
			c.log.Warn("detached release reconcile failed",
				log.Str("release", spec.Name),
				log.Str("namespace", spec.Namespace),
				log.Err(e))
			return
		}
		a.endKeep(execCtx, prep.Plan)
	}()
	return pending, &plan, nil
}

// --- ReleaseRecords adapter over ReleaseRepo ---

type records struct {
	repo *repos.ReleaseRepo
	// cancelled ends the wait for disk space to record a cast's result, which
	// holds the release. Nil never does.
	cancelled <-chan struct{}
}

// errDeployedUnrecorded is a cast that did all it had to, but whose record can't be
// written until there is disk space.
var errDeployedUnrecorded = errors.New("everything is deployed, but the release shows as pending until the server has disk space again")

func (r *records) Get(ctx context.Context, namespace, name string) (*types.Release, bool, error) {
	rel, err := r.repo.GetByName(ctx, namespace, name)
	switch {
	case err == nil:
		return rel, true, nil
	case errors.Is(err, store.ErrNotFound):
		return nil, false, nil
	default:
		// Any other failure, a closing store included, is not "no release":
		// planning it as a first install would cast over the existing one.
		return nil, false, err
	}
}

// Save records rel. If a cast's time is up or it is cancelled while the disk is
// full, its result is recorded once there is space: without it, the release
// stays pending.
func (r *records) Save(ctx context.Context, rel *types.Release, expect int) error {
	if rel.Status == types.ReleaseStatusPending {
		return r.save(ctx, rel, expect)
	}
	err := r.save(store.WaitForDisk(ctx, r.cancelled), rel, expect)
	if errors.Is(err, store.ErrDiskSpace) {
		late := deepCopy(rel)
		// Refused if another cast or uninstall has taken the release since.
		go func() { _ = r.save(store.WaitForDisk(context.Background(), nil), late, expect) }()
		if rel.Status == types.ReleaseStatusDeployed {
			return fmt.Errorf("%w: %w", errDeployedUnrecorded, err)
		}
	}
	return err
}

func (r *records) save(ctx context.Context, rel *types.Release, expect int) error {
	if expect == 0 {
		err := r.repo.Create(ctx, rel)
		if err == nil {
			return nil
		}
		if _, found, gerr := r.Get(ctx, rel.Namespace, rel.Name); gerr == nil && found {
			return fmt.Errorf("%w: %s/%s was created by another writer", release.ErrReleaseConflict, rel.Namespace, rel.Name)
		}
		return err
	}
	err := r.repo.UpdateFunc(ctx, rel.Namespace, rel.Name, func(cur *types.Release) error {
		if cur.Revision != expect {
			return fmt.Errorf("%w: %s/%s is at revision %d, expected %d",
				release.ErrReleaseConflict, rel.Namespace, rel.Name, cur.Revision, expect)
		}
		if expect == rel.Revision && cur.Operation != rel.Operation {
			return fmt.Errorf("%w: %s/%s was taken over by another cast or uninstall",
				release.ErrReleaseConflict, rel.Namespace, rel.Name)
		}
		rel.CreatedAt, rel.UpdatedAt = cur.CreatedAt, cur.UpdatedAt
		*cur = *rel
		return nil
	})
	if errors.Is(err, repos.ErrNotFound) {
		return fmt.Errorf("%w: %s/%s was deleted", release.ErrReleaseConflict, rel.Namespace, rel.Name)
	}
	return err
}

// --- LiveLookup over the cluster, reading the OwnedBy stamp ---

type liveLookup struct {
	c *Controller
	// versions, if set, gets those of the services that were looked up.
	versions map[types.OwnerRef]release.ServiceVersion
}

func (l *liveLookup) Lookup(ref types.OwnerRef) (release.LiveState, error) {
	switch ref.ResourceType {
	case types.ResourceTypeService:
		svc, err := l.c.orch.GetService(context.Background(), ref.Namespace, ref.Name)
		if err != nil {
			return absentOr(err)
		}
		var ob *types.OwnedBy
		if svc.Metadata != nil {
			ob = svc.Metadata.OwnedBy
			if l.versions != nil {
				l.versions[ref] = release.ServiceVersion{
					TemplateGeneration: svc.Metadata.TemplateGeneration, UpdatedAt: svc.Metadata.UpdatedAt}
			}
		}
		return release.LiveState{Exists: true, OwnedBy: ob}, nil
	case types.ResourceTypeSecret:
		// Read only the stored owner, not the data: a cast replacing a record
		// written under a different key, or an uninstall clearing secrets while
		// the key is missing, must still check ownership. A decrypting Get would
		// fail here (ErrUndecryptable, or the key gate) and strand the release —
		// an uninstall deletes services before secrets, so it would stop half-way.
		owner, found, err := l.c.secrets.GetOwner(context.Background(), ref.Namespace, ref.Name)
		if err != nil {
			return absentOr(err)
		}
		if !found {
			return release.LiveState{Exists: false}, nil
		}
		return release.LiveState{Exists: true, OwnedBy: owner}, nil
	case types.ResourceTypeConfigmap:
		cm, err := l.c.configs.Get(context.Background(), ref.Namespace, ref.Name)
		if err != nil {
			return absentOr(err)
		}
		return release.LiveState{Exists: true, OwnedBy: cm.OwnedBy}, nil
	case types.ResourceTypeVolume:
		v, err := l.c.volumes.Get(context.Background(), ref.Namespace, ref.Name)
		if err != nil {
			return absentOr(err)
		}
		state := release.LiveState{Exists: true, OwnedBy: v.OwnedBy, Kept: v.Kept != nil}
		if namespace, name, ok := strings.Cut(v.OwnerService, "/"); ok {
			state.MadeBy = types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: namespace, Name: name}
		}
		return state, nil
	default:
		// Shared cluster kinds are planned as ActionReference and never reach a
		// live lookup; anything else is treated as absent.
		return release.LiveState{Exists: false}, nil
	}
}

// absentOr reports a resource as absent when the lookup found nothing, and
// fails otherwise: planning a store error as "absent" would create over, or
// skip the ownership check on, whatever is really there.
func absentOr(err error) (release.LiveState, error) {
	if isAbsent(err) {
		return release.LiveState{Exists: false}, nil
	}
	return release.LiveState{}, err
}

// isAbsent reports a read or delete that found nothing under the name.
func isAbsent(err error) bool {
	return errors.Is(err, orchestrator.ErrServiceNotFound) || errors.Is(err, store.ErrNotFound)
}

// --- Applier: materialize/prune/verify against the cluster ---

type applier struct {
	c *Controller
	// keepVolumes keeps what the services it deletes made from a claimTemplate.
	keepVolumes bool
	p           Payloads
	stamp       types.OwnedBy
	// op is the Operation this cast or uninstall stamped on the release
	// record. Empty skips the holder check.
	op string
	// uninstall is set when this removes a release, which nothing rolls back.
	uninstall bool
	// started is when the cast began. A teardown that started later is an
	// operator's delete racing the cast, which the cast must not undo.
	started time.Time
	// admitCtx carries the caller's subject for admitting a change the plan
	// could not see coming: a service planned as an update that is created
	// after its teardown finishes. Nil admits nothing extra.
	admitCtx context.Context
	// found has notes about data that this cast only came across, by the key of
	// the change.
	found map[string][]string
	// spared are volumes that weren't deleted, as a service needs them.
	spared []*types.Volume

	// pre holds the pre-image of every resource this cast has touched, keyed
	// by OwnerRef.Key(), captured on the read-before-write each Apply/Prune
	// already performs. Existed=false records "was absent". Atomic rollback
	// (Revert) restores from here; the maps live only for the cast's lifetime.
	pre map[string]preImage
}

// preImage is a resource's state before this cast first touched it. Exactly
// one pointer is set when Existed is true; all are nil when it was absent.
type preImage struct {
	Existed bool
	// AppliedGeneration and AppliedTemplateGeneration are what the apply wrote.
	// A revert that has to recreate a vanished record must stamp above them, or
	// the instances the apply already created outrank the restored spec and
	// never roll back. The template one is tracked separately because raising
	// it needlessly rolls survivors the apply never touched.
	AppliedGeneration         int64
	AppliedTemplateGeneration int64
	// Pruned records that this release tombstoned the resource, which is the
	// only case where a revert should lift a teardown it finds in place.
	Pruned bool
	// DataLoss says why the service would come back without its data once
	// the prune has reached its volumes. Empty if it would not.
	DataLoss  string
	Service   *types.Service
	Secret    *types.Secret
	Configmap *types.Configmap
	Volume    *types.Volume
}

// capture records ref's pre-image once (first touch wins, so a later Prune of
// a ref the cast already updated can't overwrite the true pre-cast state).
func (a *applier) capture(ref types.OwnerRef, img preImage) {
	if a.pre == nil {
		a.pre = map[string]preImage{}
	}
	if _, ok := a.pre[ref.Key()]; ok {
		return
	}
	a.pre[ref.Key()] = img
}

// deepCopy round-trips a resource through JSON so the captured pre-image can't
// alias state the orchestrator or repos mutate later. These types already
// round-trip through JSON for storage, so the copy is faithful.
func deepCopy[T any](v *T) *T {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	out := new(T)
	if err := json.Unmarshal(b, out); err != nil {
		return nil
	}
	return out
}

// copySecret deep-copies a secret INCLUDING Data, which is json:"-" (stored
// encrypted separately) and would otherwise be dropped by the JSON round-trip —
// a revert restoring a Data-less pre-image would wipe the secret's values.
func copySecret(s *types.Secret) *types.Secret {
	out := deepCopy(s)
	if out != nil {
		// Unreadable (like Data) is json:"-", so the round-trip drops it; carry
		// it over so a pre-image captured for a record the key couldn't read is
		// recognisable and never restored over the cast's value.
		out.Unreadable = s.Unreadable
		if s.Data != nil {
			data := make(map[string]string, len(s.Data))
			for k, v := range s.Data {
				data[k] = v
			}
			out.Data = data
		}
	}
	return out
}

func (a *applier) Apply(ctx context.Context, change release.PlannedChange) error {
	ref := change.Ref
	switch ref.ResourceType {
	case types.ResourceTypeService:
		err := a.applyService(ctx, change, "")
		var td *teardownError
		// Without an ID the retry could not tell the torn-down record from
		// one someone else created, so legacy records are refused as before.
		if !errors.As(err, &td) || td.id == "" || (!a.started.IsZero() && td.since.After(a.started)) {
			return err
		}
		if err := a.c.waitForTeardown(ctx, td); err != nil {
			return err
		}
		// The plan admitted an update, but after a teardown the retry may
		// create, so it needs create too.
		if a.admitCtx != nil {
			if err := a.c.admission.AdmitReleaseChanges(a.admitCtx,
				[]release.PlannedChange{{Ref: ref, Action: release.ActionCreate}}); err != nil {
				return err
			}
		}
		// Only the torn-down record, or none: anything else under this name
		// was created by someone else while the cast waited.
		return a.applyService(ctx, change, td.id)
	case types.ResourceTypeSecret:
		s := a.p.Secrets[ref.Key()]
		if s == nil {
			return fmt.Errorf("no rendered payload for secret %s", ref.Key())
		}
		stamp := a.stamp
		s.OwnedBy = &stamp
		// The owner check and the pre-image both come from inside the write,
		// so a refused write leaves nothing for a revert to put back, and the
		// pre-image is what the write actually replaced.
		var before *types.Secret
		err := a.c.secrets.UpdateIfOwner(ctx, ref.Namespace, ref.Name, s, func(cur *types.Secret) error {
			if err := a.ownerCheck(change)(cur.OwnedBy); err != nil {
				return err
			}
			before = copySecret(cur)
			return nil
		})
		switch {
		case err == nil:
			a.capture(ref, preImage{Existed: true, Secret: before})
			return nil
		case !errors.Is(err, repos.ErrNotFound):
			return err
		}
		a.capture(ref, preImage{})
		return a.c.secrets.Create(ctx, s)
	case types.ResourceTypeConfigmap:
		cm := a.p.Configmaps[ref.Key()]
		if cm == nil {
			return fmt.Errorf("no rendered payload for configmap %s", ref.Key())
		}
		stamp := a.stamp
		cm.OwnedBy = &stamp
		var before *types.Configmap
		err := a.c.configs.UpdateIf(ctx, ref.Namespace, ref.Name, cm, func(cur *types.Configmap) error {
			if err := a.ownerCheck(change)(cur.OwnedBy); err != nil {
				return err
			}
			before = deepCopy(cur)
			return nil
		})
		switch {
		case err == nil:
			a.capture(ref, preImage{Existed: true, Configmap: before})
			return nil
		case !errors.Is(err, repos.ErrNotFound):
			return err
		}
		a.capture(ref, preImage{})
		return a.c.configs.Create(ctx, cmRef(ref), cm)
	case types.ResourceTypeVolume:
		v := a.p.Volumes[ref.Key()]
		if v == nil {
			return fmt.Errorf("no rendered payload for volume %s", ref.Key())
		}
		stamp := a.stamp
		// UpdateIf takes the control-plane fields (ID, Handle, Status,
		// bindings) from the stored volume in its transaction: a cast must not
		// set them, since a client-chosen Handle on an Available volume is
		// bind-mounted verbatim.
		update := *v
		update.OwnedBy = &stamp
		var before *types.Volume
		err := a.c.volumes.UpdateIf(ctx, &update, func(cur *types.Volume) error {
			if err := a.ownerCheck(change)(cur.OwnedBy); err != nil {
				return err
			}
			before = deepCopy(cur)
			return nil
		})
		switch {
		case err == nil:
			a.capture(ref, preImage{Existed: true, Volume: before})
			return nil
		case !errors.Is(err, repos.ErrNotFound):
			return err
		}
		a.capture(ref, preImage{})
		types.ZeroServerOwnedVolumeFields(v)
		v.OwnedBy = &stamp
		return a.c.volumes.Create(ctx, v)
	default:
		// ActionReference for shared cluster kinds (Namespace, StorageClass):
		// ensure-exists is handled by the existing cast/create-namespace paths.
		// TODO: ensure the referenced resource exists and record the dependency.
		return nil
	}
}

// mayWriteOver refuses a stored service this apply must not overwrite. One
// being torn down would take the new spec with it: a green cast and no
// service. One with an ID other than onlyID was created by someone else
// during a teardown wait. And one that changed hands since the plan is not
// taken over.
func (a *applier) mayWriteOver(stored *types.Service, change release.PlannedChange, onlyID string) error {
	ref := change.Ref
	if stored.Metadata != nil && stored.Metadata.DeletionTimestamp != nil {
		return &teardownError{ref: ref, id: stored.ID, since: *stored.Metadata.DeletionTimestamp,
			finalizers: stored.Metadata.Finalizers}
	}
	if onlyID != "" && stored.ID != onlyID {
		return fmt.Errorf("%s was created by someone else while this cast waited for its teardown; not taking it over", ref.Key())
	}
	var owner *types.OwnedBy
	if stored.Metadata != nil {
		owner = stored.Metadata.OwnedBy
	}
	return a.ownerCheck(change)(owner)
}

// ownerCheck refuses to write over a resource that changed hands since the
// plan. An adopt only takes it from the owner the plan names. Writers run it inside their transaction,
// so nothing can change between the check and the write.
func (a *applier) ownerCheck(change release.PlannedChange) func(*types.OwnedBy) error {
	return func(owner *types.OwnedBy) error {
		if owner.IsRelease(a.stamp.Release, a.stamp.Namespace) {
			return nil
		}
		if change.Action == release.ActionAdopt {
			if release.OwnerName(owner) == change.Owner {
				return nil
			}
			return fmt.Errorf("%s has another owner than when this was planned; cast again to see who owns it", change.Ref.Key())
		}
		return fmt.Errorf("%s is no longer owned by this release; cast again to see who owns it", change.Ref.Key())
	}
}

// stillOurs refuses a revert over a resource this release does not own now:
// restoring or deleting it would undo its current owner's write. A later
// revision's stamp counts as another owner: it was written by a cast that
// took the release over from this one.
func (a *applier) stillOurs(ref types.OwnerRef, owner *types.OwnedBy) error {
	if a.ours(owner) {
		return nil
	}
	return fmt.Errorf("%s is not this release's any more; leaving it as it is", ref.Key())
}

func (a *applier) ours(owner *types.OwnedBy) bool {
	return owner.IsRelease(a.stamp.Release, a.stamp.Namespace) && owner.Revision <= a.stamp.Revision
}

// stillHolds fails once another cast or uninstall has taken the release
// record from this one. Its prunes and reverts would undo that one's work.
// It is the only guard where stamps cannot tell the two apart: an uninstall
// stamps the same revision as the cast it took over, and a recreate has no
// stamp left to read.
func (a *applier) stillHolds(ctx context.Context) error {
	if a.op == "" {
		return nil
	}
	rel, err := a.c.releases.GetByName(ctx, a.stamp.Namespace, a.stamp.Release)
	if err != nil {
		return fmt.Errorf("check %s/%s is still held: %w", a.stamp.Namespace, a.stamp.Release, err)
	}
	if rel.Operation != a.op {
		return fmt.Errorf("%w: %s/%s was taken over by another cast or uninstall",
			release.ErrReleaseConflict, a.stamp.Namespace, a.stamp.Release)
	}
	return nil
}

// applyService writes the rendered service over the stored one, carrying
// server-owned state, or creates it. It returns a *teardownError when the
// stored service is being deleted. With onlyID set, it refuses to write over
// a stored service with any other ID.
func (a *applier) applyService(ctx context.Context, change release.PlannedChange, onlyID string) error {
	ref := change.Ref
	svc := a.p.Services[ref.Key()]
	if svc == nil {
		return fmt.Errorf("no rendered payload for service %s", ref.Key())
	}
	if svc.Metadata == nil {
		svc.Metadata = &types.ServiceMetadata{}
	}
	stamp := a.stamp
	svc.Metadata.OwnedBy = &stamp
	original := deepCopy(svc)
	var captured *types.Service
	var appliedGen, appliedTemplateGen int64
	err := a.c.orch.UpdateServiceFunc(ctx, ref.Namespace, ref.Name, func(stored *types.Service) error {
		// Inside the transaction, so nothing can change between the check
		// and the write.
		if err := a.mayWriteOver(stored, change, onlyID); err != nil {
			return err
		}
		captured = deepCopy(stored)
		// Start from the payload each attempt: a retry re-runs this on a
		// freshly read record, and carrying onto an already-carried service
		// would fold the previous attempt's carry in.
		next := deepCopy(original)
		if next == nil {
			return fmt.Errorf("copy rendered service %s", ref.Key())
		}
		if err := carryServerState(stored, next); err != nil {
			return err
		}
		appliedGen = next.Metadata.Generation
		appliedTemplateGen = next.Metadata.TemplateGeneration
		*stored = *next
		return nil
	})
	switch {
	case err == nil:
		a.capture(ref, preImage{Existed: true, Service: captured})
		a.noteApplied(ref, appliedGen, appliedTemplateGen)
		return nil
	case !errors.Is(err, orchestrator.ErrServiceNotFound):
		return err
	}
	a.capture(ref, preImage{})
	created := deepCopy(original)
	if created == nil {
		return fmt.Errorf("copy rendered service %s", ref.Key())
	}
	sanitizeServerFields(created)
	created.Metadata.OwnedBy = &stamp
	if err := a.keepLeftovers(ctx, created); err != nil {
		return err
	}
	return a.c.orch.CreateService(ctx, created)
}

func (a *applier) Prune(ctx context.Context, ref types.OwnerRef) error {
	// The plan checked ownership, but a cast verifies before it prunes, which
	// can take minutes. Something recreated under the name since is not ours
	// to delete.
	if err := a.stillHolds(ctx); err != nil {
		return err
	}
	state, err := (&liveLookup{c: a.c}).Lookup(ref)
	if err != nil {
		return err
	}
	if state.Exists && !a.ours(state.OwnedBy) {
		a.c.log.Info("Not pruning a resource another owner now holds", log.Str("resource", ref.Key()))
		return nil
	}
	// Capture the pre-image before deleting so an atomic rollback can restore
	// a pruned resource (capture is first-touch-wins, so this never clobbers a
	// pre-image taken before an earlier Apply of the same ref).
	_, hadPre := a.pre[ref.Key()]
	a.capturePreDelete(ctx, ref)
	dataLoss := ""
	if ref.ResourceType == types.ResourceTypeService {
		if dataLoss, err = a.c.dataLoss(ctx, ref); err != nil {
			return err
		}
	}

	if ref.ResourceType == types.ResourceTypeService {
		err := a.giveBackDropped(ctx, ref)
		if errors.Is(err, store.ErrDiskSpace) {
			return err // the next try does better
		}
		if err != nil {
			a.c.log.Warn("The service may leave volumes behind", log.Str("resource", ref.Key()), log.Err(err))
		}
	}
	outcome, err := a.deleteIfOurs(ctx, ref)
	if err != nil {
		return err
	}
	switch outcome {
	case outcomeKept, outcomeOnPurpose, outcomeGone, outcomeAlreadyDeleting:
		// This prune deleted nothing, so a rollback has nothing to restore.
		// Left here, the pre-image would have Revert recreate or rewrite our
		// old copy over its new owner, or over whoever deleted it first.
		if !hadPre {
			delete(a.pre, ref.Key())
		}
		switch outcome {
		case outcomeKept:
			a.c.log.Info("Not pruning a resource another owner now holds", log.Str("resource", ref.Key()))
		case outcomeOnPurpose:
			a.c.log.Info("Not pruning a volume that is kept on purpose", log.Str("resource", ref.Key()))
		case outcomeGone, outcomeAlreadyDeleting:
			a.c.log.Info("Not pruning a resource that is already deleted or being deleted; a rollback leaves it so", log.Str("resource", ref.Key()))
		}
	case outcomeDeleted:
		// Revert lifts or recreates only a teardown this prune started.
		if pi, ok := a.pre[ref.Key()]; ok && ref.ResourceType == types.ResourceTypeService {
			pi.Pruned = true
			pi.DataLoss = dataLoss
			a.pre[ref.Key()] = pi
		}
	}
	return nil
}

// errNotOurs aborts a delete whose resource another owner took since it was
// looked up.
var errNotOurs = errors.New("not this release's resource")

// errKeptOnPurpose aborts the delete of a volume that carries the mark.
var errKeptOnPurpose = errors.New("volume is kept on purpose")

// errBeingDeleted aborts a rollback's write over a service that someone else
// is deleting.
var errBeingDeleted = errors.New("service is being deleted")

// deleteOutcome is what deleteIfOurs did with a resource.
type deleteOutcome int

const (
	outcomeDeleted deleteOutcome = iota
	// outcomeKept: another owner holds it now, so it was left alone.
	outcomeKept
	// outcomeOnPurpose: a volume that is kept on purpose.
	outcomeOnPurpose
	// outcomeGone: it was deleted before this delete reached it.
	outcomeGone
	// outcomeAlreadyDeleting: a service someone else had already marked for
	// deletion.
	outcomeAlreadyDeleting
)

// deleteIfOurs deletes ref only if it still carries this release's stamp,
// checked inside the delete's transaction: a lookup before the delete cannot
// see a newer revision restamp it in between. It reports kept when it left
// the resource to another owner.
func (a *applier) deleteIfOurs(ctx context.Context, ref types.OwnerRef) (deleteOutcome, error) {
	check := func(owner *types.OwnedBy) error {
		if !a.ours(owner) {
			return errNotOurs
		}
		return nil
	}
	var err error
	gone := func(err error) bool { return errors.Is(err, repos.ErrNotFound) }
	switch ref.ResourceType {
	case types.ResourceTypeService:
		// A service already being deleted is not checked: whoever started
		// that, it ends with the service gone, which is all this wants.
		// TODO: honor grace period / finalizers via DeletionRequest options.
		var resp *types.DeletionResponse
		resp, err = a.c.orch.DeleteService(ctx, &types.DeletionRequest{
			Namespace:   ref.Namespace,
			Name:        ref.Name,
			ByCast:      !a.uninstall,
			KeepVolumes: a.keepVolumes,
			Precondition: func(cur *types.Service) error {
				var owner *types.OwnedBy
				if cur.Metadata != nil {
					owner = cur.Metadata.OwnedBy
				}
				return check(owner)
			},
		})
		if err == nil && resp != nil && resp.AlreadyDeleting {
			return outcomeAlreadyDeleting, nil
		}
		gone = func(err error) bool { return errors.Is(err, orchestrator.ErrServiceNotFound) }
	case types.ResourceTypeSecret:
		err = a.c.secrets.DeleteIfOwner(ctx, ref.Namespace, ref.Name, func(cur *types.Secret) error {
			return check(cur.OwnedBy)
		})
	case types.ResourceTypeConfigmap:
		err = a.c.configs.DeleteIf(ctx, ref.Namespace, ref.Name, func(cur *types.Configmap) error {
			return check(cur.OwnedBy)
		})
	case types.ResourceTypeVolume:
		if kept, err := a.keepIfNeeded(ctx, ref); err != nil || kept {
			return outcomeOnPurpose, err
		}
		// TODO: honor reclaim policy (retain → release, not destroy)
		// before deleting the volume record.
		err = a.c.volumes.DeleteIf(ctx, ref.Namespace, ref.Name, func(cur *types.Volume) error {
			if cur.Kept != nil {
				return errKeptOnPurpose
			}
			return check(cur.OwnedBy)
		})
	default:
		// Shared cluster kinds are referenced, never deleted.
		return outcomeDeleted, nil
	}
	switch {
	case err == nil:
		return outcomeDeleted, nil
	case errors.Is(err, errNotOurs):
		return outcomeKept, nil
	case errors.Is(err, errKeptOnPurpose):
		return outcomeOnPurpose, nil
	case gone(err):
		return outcomeGone, nil
	}
	return outcomeDeleted, err
}

// logLeftDeleted says what the cast's "rolled back" leaves out.
func (a *applier) logLeftDeleted(ref types.OwnerRef) {
	a.c.log.Info("Rollback leaves the service deleted, because a delete other than this cast's own asked for it",
		log.Str("service", ref.Name), log.Str("namespace", ref.Namespace))
}

// deletionRequested reports whether someone other than a cast asked for the
// deletion that removed this service.
func (a *applier) deletionRequested(ctx context.Context, ref types.OwnerRef, serviceID string) (bool, error) {
	ops, err := a.c.orch.ListDeletionOperations(ctx, ref.Namespace)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, fmt.Errorf("check who deleted %s: %w", ref.Key(), err)
	}
	return slices.ContainsFunc(ops, func(op *types.DeletionOperation) bool {
		return op.Requested && op.ServiceName == ref.Name && op.ServiceID == serviceID
	}), nil
}

func (a *applier) noteApplied(ref types.OwnerRef, generation, templateGeneration int64) {
	pi, ok := a.pre[ref.Key()]
	if !ok {
		return
	}
	if generation > pi.AppliedGeneration {
		pi.AppliedGeneration = generation
	}
	if templateGeneration > pi.AppliedTemplateGeneration {
		pi.AppliedTemplateGeneration = templateGeneration
	}
	a.pre[ref.Key()] = pi
}

// resetObservedState clears the fields the reconciler derives, so a cast
// cannot assert them. Verify polls Status, so a payload claiming Running would
// report a rollout complete before any container had been replaced, and one
// claiming Deleted makes the dataplane drop the service's network policy while its
// containers keep running. Update's stall high-water marks would seed the next
// roll. All four are recomputed on the next reconcile.
func resetObservedState(svc *types.Service) {
	svc.Instances = nil
	svc.Status = types.ServiceStatusPending
	svc.StatusReason = ""
	svc.StatusMessage = ""
	svc.Update = nil
}

// sanitizeServerFields zeroes the state the control plane owns on a service
// that is about to be created. A rendered payload is caller-supplied JSON of
// the internal type, so every one of these fields can be set by whoever built
// it; on the update path carryServerState replaces them from the store, but a
// create has nothing to replace them from. An injected generation near MaxInt64
// is the sharp case: it overflows on the next cast, after which every instance
// outranks its service and no cast can ever replace them.
func sanitizeServerFields(svc *types.Service) {
	resetObservedState(svc)
	svc.IngressCert = nil
	// Identity is the server's to mint. A payload naming an existing service's
	// ID adopts its instances, collides with it in the dataplane's per-ID
	// registration map, and shares its VIP allocation.
	svc.ID = uuid.New().String()
	// Likewise the address. The dataplane programs whatever VIP the record
	// carries as a /32 on every node, checking only that it parses, so a chosen
	// one intercepts traffic for whoever it belongs to. The castfile parser
	// already rejects the key; this is the same rule where it is enforceable.
	if svc.Discovery != nil {
		svc.Discovery.VIP = ""
	}
	owner := (*types.OwnedBy)(nil)
	if svc.Metadata != nil {
		owner = svc.Metadata.OwnedBy
	}
	svc.Metadata = &types.ServiceMetadata{OwnedBy: owner}
}

// capturePreDelete snapshots ref's current state ahead of a Prune. Best-effort:
// a lookup miss records "absent", which makes the eventual Revert a no-op.
func (a *applier) capturePreDelete(ctx context.Context, ref types.OwnerRef) {
	switch ref.ResourceType {
	case types.ResourceTypeService:
		if existing, err := a.c.orch.GetService(ctx, ref.Namespace, ref.Name); err == nil {
			a.capture(ref, preImage{Existed: true, Service: deepCopy(existing)})
			return
		}
	case types.ResourceTypeSecret:
		if existing, err := a.c.secrets.Get(ctx, ref.Namespace, ref.Name); err == nil {
			a.capture(ref, preImage{Existed: true, Secret: copySecret(existing)})
			return
		}
	case types.ResourceTypeConfigmap:
		if existing, err := a.c.configs.Get(ctx, ref.Namespace, ref.Name); err == nil {
			a.capture(ref, preImage{Existed: true, Configmap: deepCopy(existing)})
			return
		}
	case types.ResourceTypeVolume:
		if existing, err := a.c.volumes.Get(ctx, ref.Namespace, ref.Name); err == nil {
			a.capture(ref, preImage{Existed: true, Volume: deepCopy(existing)})
			return
		}
	default:
		return
	}
	a.capture(ref, preImage{})
}

// Revert restores ref to its captured pre-image (atomic rollback): absent
// before the cast → delete-if-exists; present before → restore that state via
// update-or-create. Tolerates the original change having never landed.
// Revert restores state the cluster already accepted, so it runs as a
// system write: a rollback must never be blocked by a verb the
// rolling-back subject lacks, or a failed cast would strand the cluster
// half-applied.
func (a *applier) Revert(ctx context.Context, ref types.OwnerRef) error {
	ctx = authz.WithSystem(ctx)
	pi, ok := a.pre[ref.Key()]
	if !ok {
		// No pre-image means the change never reached a mutation: capture
		// strictly precedes every Create/Update/Delete, so a change that failed
		// before touching the cluster (e.g. a missing payload) has nothing to
		// revert.
		return nil
	}
	if err := a.stillHolds(ctx); err != nil {
		return err
	}

	if !pi.Existed {
		// Created (or attempted) by this cast: remove it if it landed and is
		// still ours. What is there may be someone else's: a create that lost
		// the name to another writer, or one another release adopted since.
		state, err := (&liveLookup{c: a.c}).Lookup(ref)
		if err != nil {
			return err
		}
		if !state.Exists {
			return nil // never landed
		}
		kept := !a.ours(state.OwnedBy)
		if !kept {
			outcome, err := a.deleteIfOurs(ctx, ref)
			if err != nil {
				return err
			}
			kept = outcome == outcomeKept
		}
		if kept {
			a.c.log.Info("Not removing a resource another owner now holds", log.Str("resource", ref.Key()))
		}
		return nil
	}

	// Existed before the cast: restore the captured state (with its original
	// OwnedBy stamp) — update if still present, recreate if pruned/deleted.
	switch ref.ResourceType {
	case types.ResourceTypeService:
		if pi.Service == nil {
			return fmt.Errorf("pre-image for %s lost", ref.Key())
		}
		// Restoring the spec is not enough: the counters must move FORWARD off
		// whatever is live now. Writing the pre-image verbatim takes
		// TemplateGeneration backwards, and instances the failed cast already
		// replaced then sit above it — never "older than the template", so
		// never reconciled back to the reverted spec.
		restored := pi.Service.Discovery
		err := a.c.orch.UpdateServiceFunc(ctx, ref.Namespace, ref.Name, func(cur *types.Service) error {
			var owner *types.OwnedBy
			if cur.Metadata != nil {
				owner = cur.Metadata.OwnedBy
			}
			if err := a.stillOurs(ref, owner); err != nil {
				return err
			}
			// Someone else is deleting it, or asked to after this release did.
			// A rollback must not undo that, and must not write over it either:
			// a status other than Deleted has the dataplane register the
			// service again.
			if cur.Metadata != nil && cur.Metadata.DeletionTimestamp != nil && (!pi.Pruned || cur.Metadata.DeletionRequested) {
				return errBeingDeleted
			}
			// The teardown records that before it deletes the first volume.
			// Lifting it in this write keeps it from starting.
			if pi.DataLoss != "" && cur.Metadata != nil && cur.Metadata.DeletionTimestamp != nil && cur.Metadata.DeletingVolumes {
				return errNotRestored(ref, pi.DataLoss)
			}
			vip := ""
			if cur.Discovery != nil {
				vip = cur.Discovery.VIP
			}
			next := deepCopy(pi.Service)
			if next == nil {
				return fmt.Errorf("copy pre-image for %s", ref.Key())
			}
			if err := carryServerState(cur, next); err != nil {
				return err
			}
			// On a revert an omitted discovery field means "put it back", so
			// the pre-image replaces rather than merges. Only the VIP is kept,
			// since it is the control plane's and not the spec's.
			next.Discovery = restoreDiscovery(restored, vip)
			// Any teardown still here is the one this release's prune started.
			next.Metadata.DeletionTimestamp = nil
			next.Metadata.Finalizers = nil
			next.Metadata.DeletingVolumes = false
			*cur = *next
			return nil
		})
		if errors.Is(err, errBeingDeleted) {
			a.logLeftDeleted(ref)
			return nil
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, orchestrator.ErrServiceNotFound) {
			return err
		}
		// The record is gone. Recreating one this release did not delete would
		// undo somebody else's completed teardown, so only a prune of our own
		// is restored — but the instances the failed cast created may still be
		// running, stamped with the generation it reached.
		if !pi.Pruned {
			a.logLeftDeleted(ref)
			return nil
		}
		if requested, err := a.deletionRequested(ctx, ref, pi.Service.ID); err != nil || requested {
			if requested {
				a.logLeftDeleted(ref)
			}
			return err
		}
		if pi.DataLoss != "" {
			return errNotRestored(ref, pi.DataLoss)
		}
		next := deepCopy(pi.Service)
		if next == nil {
			return fmt.Errorf("copy pre-image for %s", ref.Key())
		}
		sanitizeServerFields(next)
		next.ID = pi.Service.ID
		if pi.Service.Metadata != nil {
			owner := next.Metadata.OwnedBy
			*next.Metadata = *pi.Service.Metadata
			next.Metadata.OwnedBy = owner
			next.Metadata.DeletionTimestamp = nil
			next.Metadata.Finalizers = nil
		}
		generation := next.Metadata.Generation
		if pi.AppliedGeneration > generation {
			generation = pi.AppliedGeneration
		}
		if generation < math.MaxInt64 {
			generation++
		}
		next.Metadata.Generation = generation
		// Only raise the template counter if the failed cast raised it. Setting
		// it to the generation unconditionally would roll every survivor the
		// cast never touched, for a spec they are already running.
		if pi.AppliedTemplateGeneration > next.Metadata.TemplateGeneration {
			next.Metadata.TemplateGeneration = generation
		}
		return a.c.orch.CreateService(ctx, next)
	case types.ResourceTypeSecret:
		if pi.Secret == nil {
			return fmt.Errorf("pre-image for %s lost", ref.Key())
		}
		if pi.Secret.Unreadable {
			// The pre-cast secret couldn't be read (written under a different
			// master key), so only its metadata was captured. Restoring that
			// would overwrite the cast's value with empty data. Leave the cast's
			// value in place and report it, as a delete-policy volume does.
			return fmt.Errorf("secret %s could not be read when the cast replaced it "+
				"(written under a different master key); its previous value can't be restored, "+
				"so the cast's value is left in place", ref.Key())
		}
		err := a.c.secrets.UpdateIfOwner(ctx, ref.Namespace, ref.Name, pi.Secret, func(cur *types.Secret) error {
			return a.stillOurs(ref, cur.OwnedBy)
		})
		if err == nil || !errors.Is(err, repos.ErrNotFound) {
			return err
		}
		return a.c.secrets.Create(ctx, pi.Secret)
	case types.ResourceTypeConfigmap:
		if pi.Configmap == nil {
			return fmt.Errorf("pre-image for %s lost", ref.Key())
		}
		err := a.c.configs.UpdateIf(ctx, ref.Namespace, ref.Name, pi.Configmap, func(cur *types.Configmap) error {
			return a.stillOurs(ref, cur.OwnedBy)
		})
		if err == nil || !errors.Is(err, repos.ErrNotFound) {
			return err
		}
		return a.c.configs.Create(ctx, cmRef(ref), pi.Configmap)
	case types.ResourceTypeVolume:
		if pi.Volume == nil {
			return fmt.Errorf("pre-image for %s lost", ref.Key())
		}
		// UpdateIf keeps the server-owned fields as they are now: putting
		// back the pre-image's Handle or Status would undo provisioning that
		// happened since, and a volume set back to Pending is provisioned
		// again.
		err := a.c.volumes.UpdateIf(ctx, pi.Volume, func(cur *types.Volume) error {
			return a.stillOurs(ref, cur.OwnedBy)
		})
		if err == nil || !errors.Is(err, repos.ErrNotFound) {
			return err
		}
		// A delete-policy volume's storage went with its record, so a
		// recreated record would point at nothing. Report it instead.
		if pi.Volume.OwnReclaimPolicy() == types.ReclaimPolicyDelete {
			return fmt.Errorf("volume %s was deleted with reclaimPolicy: delete, so its storage is gone, unless that was abandoned; "+
				"not recreating an empty record", ref.Key())
		}
		return a.c.volumes.Create(ctx, pi.Volume)
	default:
		return nil
	}
}

// verified reports whether a service has reached what the release asked for.
// A service at scale 0 never becomes Running: it is done once its latest
// generation has been reconciled and its last instance is gone.
func verified(st *types.ServiceStatusInfo) bool {
	if st.DesiredInstances == 0 {
		return st.ObservedGeneration == st.Generation && st.LiveInstances == 0
	}
	return st.Status == types.ServiceStatusRunning
}

func (a *applier) Verify(ctx context.Context, refs []types.OwnerRef) error {
	// Only services have a readiness notion to wait on; other kinds are durable
	// the moment they're written.
	var services []types.OwnerRef
	for _, r := range refs {
		if r.ResourceType == types.ResourceTypeService {
			services = append(services, r)
		}
	}
	if len(services) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, a.c.verifyTimeout)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		allReady := true
		for _, r := range services {
			st, err := a.c.orch.GetServiceStatus(ctx, r.Namespace, r.Name)
			if err != nil {
				allReady = false
				break
			}
			// At scale 0 it can only be about instances on their way out.
			if st.Status == types.ServiceStatusFailed && st.DesiredInstances > 0 {
				reason := ""
				if svc, err := a.c.orch.GetService(ctx, r.Namespace, r.Name); err == nil && svc.StatusMessage != "" {
					reason = ": " + svc.StatusMessage
				}
				return fmt.Errorf("service %s entered Failed during release verify%s", r.Key(), reason)
			}
			if !verified(st) {
				allReady = false
			}
		}
		if allReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("release verify timed out after %s: %w", a.c.verifyTimeout, ctx.Err())
		case <-ticker.C:
		}
	}
}

// cmRef builds the "configmap:name.namespace.rune" ref ConfigmapRepo.Create expects.
func cmRef(ref types.OwnerRef) string {
	return fmt.Sprintf("configmap:%s.%s.rune", ref.Name, ref.Namespace)
}

// compile-time interface checks
var (
	_ release.ReleaseRecords = (*records)(nil)
	_ release.LiveLookup     = (*liveLookup)(nil)
	_ release.Applier        = (*applier)(nil)
)

// carryServerState keeps the stored identity, VIP and metadata on a freshly
// rendered service and advances the generation counters if the spec moved, so
// an apply replaces the spec and nothing else. A rendered payload carries a new
// uuid; an instance whose ServiceID no longer matches its service classifies
// broken and is replaced outside the update budget, so a changed ID rebuilds
// the fleet instead of rolling it.
func carryServerState(stored, rendered *types.Service) error {
	if stored == nil || rendered == nil {
		return nil
	}
	if stored.Metadata != nil && stored.Metadata.Generation == math.MaxInt64 {
		// The counter cannot advance, so nothing this cast changes would ever
		// reach a container. Refuse rather than report success.
		return fmt.Errorf("service %s/%s has an exhausted generation counter", stored.Namespace, stored.Name)
	}
	// A legacy record has no ID; mint one rather than keep the payload's.
	rendered.ID = stored.ID
	if rendered.ID == "" {
		rendered.ID = uuid.New().String()
	}

	resetObservedState(rendered)
	rendered.IngressCert = stored.IngressCert // async TLS state, never in a payload

	// A rendered payload has no VIP, so a wholesale overwrite drops it.
	rendered.Discovery = types.MergeServiceDiscovery(stored.Discovery, rendered.Discovery)

	// Copy the stored metadata rather than naming fields to preserve: every
	// field on it is server-owned except OwnedBy, so one added later is
	// carried by default instead of dropped until someone extends a list here.
	owner := (*types.OwnedBy)(nil)
	if rendered.Metadata != nil {
		owner = rendered.Metadata.OwnedBy
	}
	metadata := &types.ServiceMetadata{}
	if stored.Metadata != nil {
		*metadata = *stored.Metadata
	}
	rendered.Metadata = metadata
	metadata.OwnedBy = owner
	metadata.UpdatedAt = time.Now()

	// The template hash is a subset of the full hash, so a template change
	// always moves both and the nested test cannot miss one.
	if stored.CalculateHash() != rendered.CalculateHash() {
		metadata.Generation++
		if stored.CalculateTemplateHash() != rendered.CalculateTemplateHash() {
			metadata.TemplateGeneration = metadata.Generation
		}
	}
	if rendered.Scale > 0 {
		metadata.LastNonZeroScale = rendered.Scale
	}
	return nil
}

// restoreDiscovery puts the pre-image's operator fields back and takes the VIP
// from the live record, which is the authority on it — including when it has
// none, since re-asserting a released address can point it at whoever holds it
// now.
func restoreDiscovery(preImage *types.ServiceDiscovery, vip string) *types.ServiceDiscovery {
	if preImage == nil {
		if vip == "" {
			return nil
		}
		return &types.ServiceDiscovery{VIP: vip}
	}
	out := *preImage
	out.VIP = vip
	return &out
}

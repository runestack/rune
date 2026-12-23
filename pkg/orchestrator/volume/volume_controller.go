package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/storage/driverparams"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Controller owns the lifecycle of Volume resources: it watches the
// store, picks a driver from the resolved StorageClass, and drives the
// Pending → Provisioning → Available state machine. On deletion it honours
// the reclaim policy (delete via the driver, or leave the handle in place
// for retain).
//
// Scope for this iteration is intentionally narrow:
//
//   - No claim binding (that lives with the runner-integration ticket;
//     this controller leaves Volume.BoundClaim untouched).
//
//   - No expand reconciliation (the Volume size field is observed but not
//     compared to the existing handle).
//
//   - No snapshot scheduling (handled in RUNE-071).
//
// Introduced in RUNE-069.
type Controller interface {
	Start(ctx context.Context) error
	Stop() error

	// SetEventLog wires the persisted event log (RUNE-126 Phase 2)
	// so volume status transitions surface in `rune describe`. Nil-safe.
	SetEventLog(eventLog events.EventLog)
}

// Options configures the controller. DriverConfigs is the
// per-driver-name configuration block parsed out of the runefile [storage]
// section — for example `{"local": {"localVolumeRoot": "/var/lib/rune"}}`.
// nil/missing entries are passed to the factory as nil, which all
// in-tree drivers tolerate.
type Options struct {
	Store         store.Store
	Logger        log.Logger
	DriverConfigs map[string]map[string]any

	// SecretLookup resolves `secret:<name>[.namespace.rune]/<key>`
	// references inside StorageClass / Volume parameters before the
	// controller calls the driver. Wired by cmd/runed against the
	// store-backed SecretRepo so rotation takes effect on the next
	// reconcile. nil disables resolution — secret-ref-shaped values
	// then fail Provision with a clear error (see RUNE-200 PR 3).
	SecretLookup driverparams.SecretLookup

	// DefaultStorageClass mirrors the runefile [storage].defaultStorageClass
	// knob. nil keeps the built-in default ("local"); a non-nil pointer
	// to a non-empty name promotes that class to Default:true at boot
	// (creating it as a no-op marker if needed); a non-nil pointer to
	// the empty string disables the cluster default entirely (any
	// existing Default flag is cleared, and Volumes with empty
	// storageClassName fail to resolve).
	DefaultStorageClass *string

	// PreserveOnDelete, when true, demotes ReclaimPolicy:delete to
	// retain for volumes provisioned by the in-tree "local" driver. Has
	// no effect on other drivers.
	PreserveOnDelete bool

	// Provision retry tuning. Zero values fall back to defaults
	// (5 attempts, 2s base, 30s cap) so existing callers don't need
	// updating.
	MaxProvisionAttempts int
	ProvisionBaseBackoff time.Duration
	ProvisionMaxBackoff  time.Duration

	// ReclaimRetryInterval is how often a reclaim deferred because an
	// instance still used the volume is retried. Defaults to 30s.
	ReclaimRetryInterval time.Duration
}

// volumeController is the default Controller.
//
// In addition to the Volume reconciliation loop, the controller also owns
// the at-most-one-Default `StorageClass` invariant. The full design (see
// RUNE-073) calls for the API server to enforce this on the write path,
// but until that lands the controller re-asserts the invariant at boot
// (after seeding) and on every StorageClass Create/Update event: when a
// new class arrives with `Default:true`, all other Default classes are
// flipped to `false` so the most recent write wins.
type volumeController struct {
	store         store.Store
	logger        log.Logger
	driverConfigs map[string]map[string]any
	secretLookup  driverparams.SecretLookup

	// events is the optional persisted event log (RUNE-126 Phase 2).
	// Set after construction via SetEventLog; nil-safe.
	events events.EventLog

	// Operator-supplied [storage] knobs.
	defaultStorageClass *string
	preserveOnDelete    bool

	// Cached driver instances keyed by driver name. Drivers are stateless
	// for the purposes of the controller, so a single instance per
	// configured driver name is enough.
	driverMu sync.RWMutex
	drivers  map[string]driver.Driver

	// internalSCUpdates suppresses the uniqueness enforcer's own
	// StorageClass writes.
	internalSCUpdates sync.Map

	// Provision retry/backoff state. Indexed by "<namespace>/<name>".
	// retries holds the attempt count so far; retryTimers holds the
	// pending re-arm timer (if any). Both are protected by retryMu.
	retryMu sync.Mutex

	// pendingReclaims holds deleted reclaimPolicy: delete volumes whose
	// storage could not be deleted yet because an instance still used
	// them, keyed "<namespace>/<name>". The row is already gone, so this
	// is the only record; it does not survive a restart (Stop logs what
	// is left). Guarded by pendingMu.
	pendingMu            sync.Mutex
	pendingReclaims      map[string]*pendingReclaim
	reclaimRetryInterval time.Duration
	retries              map[string]int
	retryTimers          map[string]*retryTimer
	// retryQueue carries due provision retries to the watch loop, so every
	// Provision runs on that one goroutine and two can never overlap.
	retryQueue chan volumeRef
	// unfinished carries the volumes that an earlier run of runed didn't finish
	// to the watch loop, for the same reason.
	unfinished  chan volumeRef
	maxAttempts int
	baseBackoff time.Duration
	maxBackoff  time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewController constructs a Controller.
func NewController(opts Options) (Controller, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("volume controller: store is required")
	}
	if opts.Logger == nil {
		return nil, fmt.Errorf("volume controller: logger is required")
	}
	maxAttempts := opts.MaxProvisionAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	base := opts.ProvisionBaseBackoff
	if base <= 0 {
		base = 2 * time.Second
	}
	max := opts.ProvisionMaxBackoff
	if max <= 0 {
		max = 30 * time.Second
	}
	if max < base {
		max = base
	}
	reclaimEvery := opts.ReclaimRetryInterval
	if reclaimEvery <= 0 {
		reclaimEvery = 30 * time.Second
	}
	return &volumeController{
		store:                opts.Store,
		logger:               opts.Logger.WithComponent("volume-controller"),
		driverConfigs:        opts.DriverConfigs,
		secretLookup:         opts.SecretLookup,
		defaultStorageClass:  opts.DefaultStorageClass,
		preserveOnDelete:     opts.PreserveOnDelete,
		drivers:              make(map[string]driver.Driver),
		retries:              make(map[string]int),
		retryTimers:          make(map[string]*retryTimer),
		retryQueue:           make(chan volumeRef, 64),
		unfinished:           make(chan volumeRef),
		maxAttempts:          maxAttempts,
		baseBackoff:          base,
		maxBackoff:           max,
		pendingReclaims:      make(map[string]*pendingReclaim),
		reclaimRetryInterval: reclaimEvery,
	}, nil
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

func (c *volumeController) Start(ctx context.Context) error {
	c.ctx, c.cancel = store.WithCancelWaitingForDisk(ctx)
	if err := c.seedBuiltInStorageClasses(ctx); err != nil {
		// Seeding failure must not prevent the controller from starting:
		// the watch loop is the source of truth and the operator can recover
		// by hand-creating the classes. Log loudly and continue.
		c.logger.Error("Failed to seed built-in storage classes", log.Err(err))
	}
	if err := c.applyDefaultStorageClassConfig(ctx); err != nil {
		c.logger.Error("Failed to apply [storage].defaultStorageClass", log.Err(err))
	}
	keep := ""
	if c.defaultStorageClass != nil {
		keep = *c.defaultStorageClass
	}
	if err := c.enforceDefaultStorageClassUniqueness(ctx, keep); err != nil {
		c.logger.Error("Failed to enforce Default StorageClass uniqueness at boot", log.Err(err))
	}
	watchCh, err := c.store.Watch(c.ctx, types.ResourceTypeVolume, "")
	if err != nil {
		return fmt.Errorf("volume controller: watch: %w", err)
	}
	scWatchCh, err := c.store.Watch(c.ctx, types.ResourceTypeStorageClass, "")
	if err != nil {
		return fmt.Errorf("volume controller: storage-class watch: %w", err)
	}
	// After the watch is set up, so that no volume is missed in between.
	unfinished, err := c.listUnfinished(ctx)
	if err != nil {
		c.logger.Error("Failed to look for volumes that aren't finished; they stay as they are", log.Err(err))
	}
	c.wg.Add(3)
	go c.queueUnfinished(unfinished)
	go c.run(watchCh)
	go c.runStorageClassWatch(scWatchCh)
	c.logger.Info("Volume controller started")
	return nil
}

func (c *volumeController) Stop() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.retryMu.Lock()
	for k, t := range c.retryTimers {
		t.Stop()
		delete(c.retryTimers, k)
	}
	clear(c.retries)
	c.retryMu.Unlock()
	c.wg.Wait()
	c.pendingMu.Lock()
	for key, p := range c.pendingReclaims {
		c.logger.Warn("Deferred volume reclaim not done before stop; backing storage is left in place",
			log.Str("volume", key), log.Str("handle", p.vol.Handle))
	}
	c.pendingMu.Unlock()
	c.logger.Info("Volume controller stopped")
	return nil
}

func (c *volumeController) run(initial <-chan store.WatchEvent) {
	defer c.wg.Done()
	watchCh := initial
	reclaimTick := time.NewTicker(c.reclaimRetryInterval)
	defer reclaimTick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-reclaimTick.C:
			c.retryPendingReclaims(c.ctx)
		case ref := <-c.retryQueue:
			c.retryProvision(ref)
		case ref := <-c.unfinished:
			c.takeUp(c.ctx, ref)
		case ev, ok := <-watchCh:
			if !ok {
				// Re-establish watch on close — the badger store recreates
				// channels across restarts.
				next, err := c.store.Watch(c.ctx, types.ResourceTypeVolume, "")
				if err != nil {
					if errors.Is(c.ctx.Err(), context.Canceled) {
						return
					}
					c.logger.Error("Volume watch restart failed",
						log.Err(err))
					time.Sleep(2 * time.Second)
					continue
				}
				watchCh = next
				continue
			}
			if c.isSelfUpdate(ev) {
				continue
			}
			if err := c.handle(c.ctx, ev); err != nil {
				c.logger.Error("Volume event handling failed",
					log.Str("namespace", ev.Namespace),
					log.Str("name", ev.Name),
					log.Str("type", string(ev.Type)),
					log.Err(err))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Event dispatch
// ---------------------------------------------------------------------------

func (c *volumeController) handle(ctx context.Context, ev store.WatchEvent) error {
	switch ev.Type {
	case store.WatchEventCreated, store.WatchEventUpdated:
		// Reconcile the volume as stored now, not as the event saw it. Events
		// queue while a reconcile runs a Provision, so an event written
		// during it still carries Status=Provisioning, and acting on that
		// snapshot would provision the volume a second time.
		var live types.Volume
		if err := c.store.Get(ctx, types.ResourceTypeVolume, ev.Namespace, ev.Name, &live); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil // deleted since; its delete event follows
			}
			return fmt.Errorf("re-read volume %s/%s: %w", ev.Namespace, ev.Name, err)
		}
		if live.Status == types.VolumeStatusProvisioning {
			// No attempt is under way, as they all run on this goroutine. So
			// this is one that was cut off, or whose result couldn't be stored.
			return c.resume(ctx, &live)
		}
		return c.reconcile(ctx, &live)
	case store.WatchEventDeleted:
		vol, err := deletedVolume(ev.Resource)
		if err != nil {
			// Without the row there is no handle or reclaim policy, so a
			// reclaimPolicy: delete volume's backing storage is left behind.
			c.logger.Warn("Volume delete event has no usable body; backing storage is not reclaimed",
				log.Str("namespace", ev.Namespace),
				log.Str("name", ev.Name),
				log.Err(err))
			return nil
		}
		return c.handleDeleted(ctx, vol)
	default:
		return nil
	}
}

// reconcile drives Pending/Provisioning volumes to Available. It is a no-op
// for volumes already in a terminal-ish state (Available, Bound, Released,
// Failed, Stalled) — those transitions belong to the binder/claim system,
// not here.
//
// Pending entry implicitly clears any in-memory retry/backoff bookkeeping
// (see clearRetry) so an explicit operator retry — `rune volume
// retry-provision` flips status back to Pending via the API — restarts
// the attempt counter from 1. Provisioning re-entry preserves it so a
// scheduled retry continues to count up against MaxProvisionAttempts.
func (c *volumeController) reconcile(ctx context.Context, vol *types.Volume) error {
	switch vol.Status {
	case "", types.VolumeStatusPending:
		// Fresh attempt — reset retry state.
		c.clearRetry(volumeKey(vol.Namespace, vol.Name))
	case types.VolumeStatusProvisioning:
		// Mid-flight; preserve retry counter.
	default:
		return nil
	}

	class, err := c.resolveStorageClass(ctx, vol)
	if err != nil {
		return c.markFailed(ctx, vol, "StorageClassMissing", err.Error())
	}

	// Stamp the resolved class onto the record when it was left empty. A volume
	// created from a claimTemplate without an explicit storageClassName
	// provisions fine here (resolveStorageClass falls back to the cluster-default
	// class), but the record's StorageClassName stayed empty — and the node agent
	// refuses to mount a volume with no storageClassName, looping forever (#103).
	// Persisting the resolved name closes that gap; the updateStatus calls below
	// write it through to the store. Defaulting is the documented behavior, so
	// this is the correct place to make it durable.
	if vol.StorageClassName == "" {
		vol.StorageClassName = class.Name
	}

	d, err := c.driverFor(class.Driver)
	if err != nil {
		return c.markFailed(ctx, vol, "DriverUnavailable", err.Error())
	}

	merged := mergeParameters(class.Parameters, vol.Parameters)

	// Mark Provisioning before the call so an operator watching the
	// resource sees the transition even on a long-running provision.
	if vol.Status != types.VolumeStatusProvisioning {
		if err := c.updateStatus(ctx, vol, types.VolumeStatusProvisioning, "", ""); err != nil {
			return err
		}
		// That write refreshed vol. If its class changed since this reconcile
		// resolved one, nothing is provisioned yet: start over under the
		// class the volume names now.
		if vol.StorageClassName != class.Name {
			return c.reconcile(ctx, vol)
		}
	}

	// Restore-from-snapshot path: when a Volume carries the
	// well-known parameter "rune.io/restoreFromSnapshot=<ns>/<name>",
	// route this reconcile through Driver.RestoreFromSnapshot instead
	// of Driver.Provision. The SnapshotService stamps the parameter
	// when handling RestoreVolume.
	if ref, ok := merged[types.RestoreFromSnapshotParam]; ok && ref != "" {
		handle, err := c.restoreFromSnapshot(ctx, vol, class, merged, ref, d)
		if errors.Is(err, driver.ErrHasData) {
			// Trying again doesn't help until the data is gone, or someone has
			// decided about it.
			return c.markFailed(ctx, vol, types.VolumeReasonTargetHasData, c.hasDataMessage(vol, err))
		}
		if err != nil {
			return c.handleProvisionFail(ctx, vol, err)
		}
		vol.Handle = string(handle)
		// The snapshot's data has replaced whatever init steps left there.
		if _, err := c.takeUnfinishedInit(ctx, vol); err != nil {
			return c.handleProvisionFail(ctx, vol, err)
		}
		c.clearRetry(volumeKey(vol.Namespace, vol.Name))
		err = c.updateStatus(ctx, vol, types.VolumeStatusAvailable, "", "", withHandle)
		if errors.Is(err, store.ErrNotFound) {
			// The volume was deleted meanwhile. Nothing has used the copy, and it
			// would stand in the way of a new volume with that name.
			return c.reclaim(ctx, vol)
		}
		if err != nil {
			c.logUnrecorded(vol, err)
		}
		return err
	}

	sizeBytes, err := volumeSizeBytes(vol)
	if err != nil {
		// An unparseable Size is a spec error, not a transient driver
		// failure — fail terminally rather than burn retry budget.
		return c.markFailed(ctx, vol, "InvalidSize", err.Error())
	}

	resolved, err := driverparams.Resolve(ctx, merged, vol.Namespace, c.secretLookup)
	if err != nil {
		// Failure to resolve a secret ref is a spec error in practice
		// (typo / missing secret). Mark Failed; retry won't help.
		return c.markFailed(ctx, vol, "InvalidParameters", err.Error())
	}
	opctx := driver.OpContext{
		StorageClass: class,
		Volume:       vol,
		Parameters:   resolved,
	}
	found := false
	handle, err := d.Provision(ctx, opctx, driver.ProvisionRequest{
		SizeBytes:     sizeBytes,
		FoundExisting: func() { found = true },
	})
	if err != nil {
		return c.handleProvisionFail(ctx, vol, err)
	}

	vol.Handle = string(handle)
	if vol.Initializing, err = c.takeUnfinishedInit(ctx, vol); err != nil {
		return c.handleProvisionFail(ctx, vol, err)
	}
	// Snapshot the merged driver parameters onto the Volume so that
	// reclaim Delete / agent Detach / agent Unmount have something to
	// consult even if the StorageClass is deleted before its volumes.
	// Stores a copy so subsequent mutations to `merged` don't leak.
	vol.DriverParameters = copyStringMap(merged)
	c.clearRetry(volumeKey(vol.Namespace, vol.Name))
	also := []provisioned{withHandle, withDriverParameters, withInitializing}
	if found {
		also = append(also, keepFoundStorage)
	}
	if err := c.updateStatus(ctx, vol, types.VolumeStatusAvailable, "", "", also...); err != nil {
		c.logUnrecorded(vol, err)
		return err
	}
	if found && vol.Kept != nil {
		c.emit(types.EventLevelWarn, vol, "ExistingStorageFound",
			"the volume's storage was there before. It stays unless someone deletes the volume by name: "+vol.Handle)
	}
	return nil
}

// logUnrecorded says where the storage of vol is after err kept it from being
// recorded, as only the log knows about it now.
func (c *volumeController) logUnrecorded(vol *types.Volume, err error) {
	fields := []log.Field{log.Str("volume", volumeKey(vol.Namespace, vol.Name)), log.Str("handle", vol.Handle), log.Err(err)}
	if errors.Is(err, store.ErrNotFound) {
		c.logger.Warn("Volume deleted during provisioning; its storage is left behind", fields...)
		return
	}
	c.logger.Error("Created a volume but could not record it", fields...)
}

// handleProvisionFail records a Provision attempt failure, schedules a
// retry with exponential backoff, and transitions the volume to
// VolumeStatusStalled once MaxProvisionAttempts has been exceeded.
//
// While retries are scheduled the volume sits at VolumeStatusFailed with
// reason "ProvisionFailedWillRetry" and a message that includes the
// remaining attempt count + next-retry delay; once exhausted, it
// transitions to VolumeStatusStalled with reason
// "ProvisionRetriesExhausted" — terminal until an operator runs
// `rune volume retry-provision`.
func (c *volumeController) handleProvisionFail(ctx context.Context, vol *types.Volume, provErr error) error {
	key := volumeKey(vol.Namespace, vol.Name)

	c.retryMu.Lock()
	if t := c.retryTimers[key]; t != nil {
		t.Stop()
		delete(c.retryTimers, key)
	}
	attempts := c.retries[key] + 1
	c.retries[key] = attempts

	if attempts >= c.maxAttempts {
		delete(c.retries, key)
		c.retryMu.Unlock()
		c.logger.Warn("Volume provision retries exhausted; marking Stalled",
			log.Str("namespace", vol.Namespace),
			log.Str("name", vol.Name),
			log.Int("attempts", attempts),
			log.Err(provErr))
		return c.updateStatus(ctx, vol, types.VolumeStatusStalled,
			"ProvisionRetriesExhausted",
			fmt.Sprintf("provision failed after %d attempts: %v (rune volume retry-provision to re-arm)", attempts, provErr))
	}

	delay := c.backoffFor(attempts)
	rt := &retryTimer{}
	ref := volumeRef{ns: vol.Namespace, name: vol.Name, timer: rt}
	rt.Timer = time.AfterFunc(delay, func() {
		select {
		case c.retryQueue <- ref:
		case <-c.ctx.Done():
		}
	})
	c.retryTimers[key] = rt
	c.retryMu.Unlock()

	c.logger.Info("Volume provision failed; scheduling retry",
		log.Str("namespace", vol.Namespace),
		log.Str("name", vol.Name),
		log.Int("attempt", attempts),
		log.Int("max", c.maxAttempts),
		log.Duration("delay", delay),
		log.Err(provErr))
	return c.updateStatus(ctx, vol, types.VolumeStatusFailed,
		types.VolumeReasonProvisionFailedWillRetry,
		fmt.Sprintf("attempt %d/%d failed: %v (next retry in %s)", attempts, c.maxAttempts, provErr, delay))
}

// volumeRef names a volume for a due provision retry, and the timer that
// fired it.
type volumeRef struct {
	ns, name string
	timer    *retryTimer
}

// retryTimer is a pending retry. Its address identifies it: a fired timer's
// ref can wait in the queue while a newer failure arms a replacement, and
// only the current timer's ref may provision.
type retryTimer struct{ *time.Timer }

// retryProvision runs a due provision retry. It is called on the watch
// loop, so it never overlaps another reconcile of any volume: an
// operator's retry-provision or any other write that lands meanwhile is
// handled after it, against the row it leaves.
func (c *volumeController) retryProvision(ref volumeRef) {
	if c.ctx == nil || c.ctx.Err() != nil {
		return
	}
	ns, name := ref.ns, ref.name
	key := volumeKey(ns, name)
	c.retryMu.Lock()
	if c.retryTimers[key] != ref.timer {
		// Superseded: a later failure armed a new timer, or the retry was
		// cleared. Provisioning now would skip that timer's backoff.
		c.retryMu.Unlock()
		return
	}
	delete(c.retryTimers, key)
	c.retryMu.Unlock()

	var v types.Volume
	if err := c.store.Get(c.ctx, types.ResourceTypeVolume, ns, name, &v); err != nil {
		c.logger.Warn("Volume retry: get failed",
			log.Str("namespace", ns), log.Str("name", name), log.Err(err))
		return
	}
	// If the operator has moved the volume out of the retry path (deleted
	// it, or retry-provision set it Pending and that was reconciled), bail.
	if v.Status != types.VolumeStatusFailed {
		return
	}
	// Provisioning locally, not in the store: reconcile then keeps the
	// in-memory attempt counter.
	v.Status = types.VolumeStatusProvisioning
	if err := c.reconcile(c.ctx, &v); err != nil {
		c.logger.Error("Volume retry: reconcile failed",
			log.Str("namespace", ns), log.Str("name", name), log.Err(err))
	}
}

// backoffFor returns the delay to wait before the (attempt+1)-th retry.
// Exponential with a cap at maxBackoff; attempt is 1-based.
func (c *volumeController) backoffFor(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := c.baseBackoff
	for i := 1; i < attempt && d < c.maxBackoff; i++ {
		d *= 2
	}
	if d > c.maxBackoff {
		d = c.maxBackoff
	}
	return d
}

// clearRetry stops any pending backoff timer and forgets the attempt
// counter for the given volume key. Safe to call when no entry exists.
func (c *volumeController) clearRetry(key string) {
	c.retryMu.Lock()
	defer c.retryMu.Unlock()
	if t := c.retryTimers[key]; t != nil {
		t.Stop()
		delete(c.retryTimers, key)
	}
	delete(c.retries, key)
}

// deletedVolume recovers the Volume from a delete event. The Badger store
// emits the deleted row as it decodes it without a target type, a
// map[string]interface{}, so it is re-decoded here; a failed type
// assertion used to skip reclaim entirely.
func deletedVolume(resource interface{}) (*types.Volume, error) {
	switch r := resource.(type) {
	case *types.Volume:
		return r, nil
	case types.Volume:
		return &r, nil
	case nil:
		return nil, errors.New("event carries no resource")
	}
	b, err := json.Marshal(resource)
	if err != nil {
		return nil, fmt.Errorf("re-encode %T: %w", resource, err)
	}
	var vol types.Volume
	if err := json.Unmarshal(b, &vol); err != nil {
		return nil, fmt.Errorf("decode %T as a volume: %w", resource, err)
	}
	return &vol, nil
}

// handleDeleted runs the reclaim path. The store has already removed the
// Volume row; we only need to honour the policy that was on it.
func (c *volumeController) handleDeleted(ctx context.Context, vol *types.Volume) error {
	c.clearRetry(volumeKey(vol.Namespace, vol.Name))
	if vol.Handle == "" {
		// Never provisioned — nothing to clean up.
		return nil
	}
	c.keepUnfinishedInit(ctx, vol)
	switch vol.ReclaimPolicy {
	case types.ReclaimPolicyRetain, "":
		c.logger.Info("Retaining volume handle on delete",
			log.Str("namespace", vol.Namespace),
			log.Str("name", vol.Name),
			log.Str("handle", vol.Handle))
		return nil
	case types.ReclaimPolicyDelete:
		// fall through
	default:
		c.logger.Warn("Unknown reclaim policy; defaulting to retain",
			log.Str("policy", string(vol.ReclaimPolicy)),
			log.Str("namespace", vol.Namespace),
			log.Str("name", vol.Name))
		return nil
	}
	// The row can be deleted while instances still mount the volume
	// (a service teardown tombstones them asynchronously). Deleting the
	// storage then would pull it from under a running container, so the
	// reclaim waits until nothing uses it.
	if users := c.volumeUsers(ctx, vol); len(users) > 0 {
		c.deferReclaim(vol, users)
		return nil
	}
	return c.reclaim(ctx, vol)
}

// reclaim deletes a deleted volume's backing storage through its driver.
func (c *volumeController) reclaim(ctx context.Context, vol *types.Volume) error {
	// Resolve driver: prefer the StorageClass on the dying volume, but
	// it may already be gone if the operator deleted both at once. Fall
	// back to the volume's parameters / cached driver.
	driverName := ""
	var class *types.StorageClass
	if c, err := c.resolveStorageClass(ctx, vol); err == nil {
		class = c
		driverName = c.Driver
	}
	if driverName == "" {
		c.logger.Warn("Cannot resolve driver for reclaim; leaving handle in place",
			log.Str("namespace", vol.Namespace),
			log.Str("name", vol.Name),
			log.Str("handle", vol.Handle))
		return nil
	}
	// Honour the runefile [storage].preserveOnDelete knob: when set and
	// the volume was provisioned by the in-tree "local" driver, treat
	// reclaimPolicy:delete as retain. Other drivers (operator-owned
	// host paths, cloud block devices) are unaffected.
	if c.preserveOnDelete && driverName == "local" {
		c.logger.Info("Preserving local volume on delete (storage.preserveOnDelete=true)",
			log.Str("namespace", vol.Namespace),
			log.Str("name", vol.Name),
			log.Str("handle", vol.Handle))
		return nil
	}
	d, err := c.driverFor(driverName)
	if err != nil {
		return fmt.Errorf("reclaim: driver %q: %w", driverName, err)
	}
	// Build the OpContext for Delete. When the class is gone, fall
	// back to vol.DriverParameters (PR 2 snapshot) layered with
	// vol.Parameters; otherwise merge live class + volume parameters.
	// Resolve any secret refs in the result before handing to the
	// driver so it sees plaintext values (PR 3).
	params := reclaimParameters(class, vol)
	resolved, err := driverparams.Resolve(ctx, params, vol.Namespace, c.secretLookup)
	if err != nil {
		return fmt.Errorf("reclaim: resolve driver parameters: %w", err)
	}
	opctx := driver.OpContext{
		StorageClass: class,
		Volume:       vol,
		Parameters:   resolved,
	}
	if err := d.Delete(ctx, opctx, driver.VolumeHandle(vol.Handle)); err != nil {
		// The volume has no record any more that could say so.
		c.emit(types.EventLevelError, vol, "StorageLeftBehind",
			"the volume is deleted, but its storage is still there: "+vol.Handle+". runed's log says why. "+
				"Don't delete it by hand if there is a volume with this name again, which may use it")
		return fmt.Errorf("reclaim: driver Delete: %w", err)
	}
	c.logger.Info("Reclaimed volume",
		log.Str("namespace", vol.Namespace),
		log.Str("name", vol.Name),
		log.Str("handle", vol.Handle),
		log.Str("driver", driverName))
	return nil
}

// volumeUsers lists the instances, in any namespace and any state but
// Deleted, that still mount vol. If instances cannot be listed it
// reports the error as a user, so the reclaim waits rather than guesses.
//
// Known limitation: an instance records its mounts only once its
// volumes are ready, bound and mounted, which can take up to about 100s.
// An instance created against this volume just before the row was
// deleted is not yet visible here, so a reclaim can run in that window.
// The row is already gone by then, so that instance's own mount
// resolution fails rather than binding the reclaimed storage.
func (c *volumeController) volumeUsers(ctx context.Context, vol *types.Volume) []string {
	var insts []types.Instance
	if err := c.store.ListAll(ctx, types.ResourceTypeInstance, &insts); err != nil {
		return []string{"(cannot list instances: " + err.Error() + ")"}
	}
	var users []string
	for i := range insts {
		inst := &insts[i]
		if inst.Status == types.InstanceStatusDeleted || inst.Metadata == nil {
			continue
		}
		for _, m := range inst.Metadata.VolumeMounts {
			ns := m.VolumeNamespace
			if ns == "" {
				ns = inst.Namespace
			}
			if m.VolumeName == vol.Name && types.NS(ns) == types.NS(vol.Namespace) {
				users = append(users, inst.Namespace+"/"+inst.Name)
				break
			}
		}
	}
	return users
}

// pendingReclaim is a deferred reclaim and when it was last reported.
type pendingReclaim struct {
	vol      *types.Volume
	since    time.Time
	lastWarn time.Time
}

// reclaimWaitWarnEvery is how often a deferral that has not cleared is
// reported again, so storage held by a stuck instance stays visible.
const reclaimWaitWarnEvery = 10 * time.Minute

func (c *volumeController) deferReclaim(vol *types.Volume, users []string) {
	now := time.Now()
	c.pendingMu.Lock()
	c.pendingReclaims[vol.Namespace+"/"+vol.Name] = &pendingReclaim{vol: vol, since: now, lastWarn: now}
	c.pendingMu.Unlock()
	c.logger.Info("Deferring volume reclaim: still in use",
		log.Str("namespace", vol.Namespace),
		log.Str("name", vol.Name),
		log.Str("used_by", strings.Join(users, ", ")))
}

// retryPendingReclaims reclaims deferred volumes that nothing uses any
// more. One that has come back (a row with the same name and handle) is
// dropped: its storage is live again.
func (c *volumeController) retryPendingReclaims(ctx context.Context) {
	c.pendingMu.Lock()
	pending := make(map[string]*pendingReclaim, len(c.pendingReclaims))
	for k, v := range c.pendingReclaims {
		pending[k] = v
	}
	c.pendingMu.Unlock()
	for key, p := range pending {
		vol := p.vol
		var live types.Volume
		if err := c.store.Get(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &live); err == nil && live.Handle == vol.Handle {
			c.dropPending(key)
			continue
		}
		if users := c.volumeUsers(ctx, vol); len(users) > 0 {
			c.warnStillWaiting(p, users)
			continue
		}
		if err := c.reclaim(ctx, vol); err != nil {
			c.logger.Warn("Deferred volume reclaim failed; will retry",
				log.Str("namespace", vol.Namespace),
				log.Str("name", vol.Name),
				log.Err(err))
			continue
		}
		c.dropPending(key)
		if err := c.restoreAfterReclaim(ctx, vol.Namespace, vol.Name); err != nil {
			c.logger.Warn("Couldn't restore a volume from its snapshot", log.Str("volume", key), log.Err(err))
		}
	}
}

// restoreAfterReclaim restores a volume that was refused because its directory
// still had the data of a deleted volume, which is gone now.
func (c *volumeController) restoreAfterReclaim(ctx context.Context, ns, name string) error {
	var vol types.Volume
	if err := c.store.Get(ctx, types.ResourceTypeVolume, ns, name, &vol); err != nil {
		if store.IsNotFoundError(err) {
			return nil
		}
		return err
	}
	if vol.Status != types.VolumeStatusFailed || vol.StatusReason != types.VolumeReasonTargetHasData {
		return nil
	}
	vol.Status = types.VolumeStatusPending
	return c.reconcile(ctx, &vol)
}

// hasDataMessage says how to go on with a volume that wasn't restored from its
// snapshot because of err, driver.ErrHasData.
func (c *volumeController) hasDataMessage(vol *types.Volume, err error) string {
	c.pendingMu.Lock()
	pending := c.pendingReclaims[volumeKey(vol.Namespace, vol.Name)] != nil
	c.pendingMu.Unlock()
	if pending {
		return fmt.Sprintf("%v. It is from a deleted volume with this name, and is deleted once no instance uses it. The snapshot is restored after that", err)
	}
	restore := fmt.Sprintf("%v. To restore the snapshot, move that data away and run `rune volume retry-provision %s -n %s`", err, vol.Name, vol.Namespace)
	if ns, svc, ok := strings.Cut(vol.OwnerService, "/"); ok {
		again := fmt.Sprintf("`rune restart %s -n %s`", svc, ns)
		return restore + ", then " + again + " if the service doesn't start. To keep the data, cast without the parameter " +
			types.RestoreFromSnapshotParam + ", delete this volume, which leaves the data in place, and run " + again
	}
	return restore + ". To keep the data, delete this volume, which leaves the data in place, and create it again without the parameter " + types.RestoreFromSnapshotParam +
		". You can also restore the snapshot under another name"
}

func (c *volumeController) warnStillWaiting(p *pendingReclaim, users []string) {
	c.pendingMu.Lock()
	due := time.Since(p.lastWarn) >= reclaimWaitWarnEvery
	if due {
		p.lastWarn = time.Now()
	}
	c.pendingMu.Unlock()
	if due {
		c.logger.Warn("Still waiting to reclaim a deleted volume; its storage is held",
			log.Str("namespace", p.vol.Namespace),
			log.Str("name", p.vol.Name),
			log.Str("used_by", strings.Join(users, ", ")),
			log.Str("waiting", time.Since(p.since).Round(time.Second).String()))
	}
}

func (c *volumeController) dropPending(key string) {
	c.pendingMu.Lock()
	delete(c.pendingReclaims, key)
	c.pendingMu.Unlock()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func (c *volumeController) resolveStorageClass(ctx context.Context, vol *types.Volume) (*types.StorageClass, error) {
	name := vol.StorageClassName
	if name == "" {
		// Fall back to the cluster-default class. Both the API server
		// (RUNE-073) and the seeder maintain the at-most-one invariant; if
		// somehow zero or many are flagged here we treat it as a hard error
		// rather than guessing.
		def, err := c.findDefaultStorageClass(ctx)
		if err != nil {
			return nil, fmt.Errorf("volume %q has empty storageClassName and no default class: %w", vol.Name, err)
		}
		name = def.Name
	}
	var sc types.StorageClass
	if err := c.store.Get(ctx, types.ResourceTypeStorageClass, "", name, &sc); err != nil {
		return nil, fmt.Errorf("get storage class %q: %w", name, err)
	}
	return &sc, nil
}

// findDefaultStorageClass returns the single StorageClass with Default:true
// in the store. Returns an error if zero or more than one are flagged.
func (c *volumeController) findDefaultStorageClass(ctx context.Context) (*types.StorageClass, error) {
	var all []types.StorageClass
	if err := c.store.List(ctx, types.ResourceTypeStorageClass, "", &all); err != nil {
		return nil, fmt.Errorf("list storage classes: %w", err)
	}
	var found *types.StorageClass
	for i := range all {
		if !all[i].Default {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("multiple storage classes marked Default (%q and %q); fix one", found.Name, all[i].Name)
		}
		found = &all[i]
	}
	if found == nil {
		return nil, fmt.Errorf("no storage class marked Default")
	}
	return found, nil
}

// runStorageClassWatch listens for StorageClass changes and enforces the
// at-most-one-Default invariant. When a Create or Update event lands a
// class with Default:true, all other Default classes are flipped to
// false so the most recent write wins atomically. Self-writes are
// suppressed via internalSCUpdates so the demotion does not loop.
func (c *volumeController) runStorageClassWatch(initial <-chan store.WatchEvent) {
	defer c.wg.Done()
	watchCh := initial
	for {
		select {
		case <-c.ctx.Done():
			return
		case ev, ok := <-watchCh:
			if !ok {
				next, err := c.store.Watch(c.ctx, types.ResourceTypeStorageClass, "")
				if err != nil {
					if errors.Is(c.ctx.Err(), context.Canceled) {
						return
					}
					c.logger.Error("StorageClass watch restart failed",
						log.Err(err))
					time.Sleep(2 * time.Second)
					continue
				}
				watchCh = next
				continue
			}
			if c.isSelfStorageClassUpdate(ev) {
				continue
			}
			if ev.Type != store.WatchEventCreated && ev.Type != store.WatchEventUpdated {
				continue
			}
			sc, ok := ev.Resource.(*types.StorageClass)
			if !ok || sc == nil || !sc.Default {
				continue
			}
			if err := c.enforceDefaultStorageClassUniqueness(c.ctx, sc.Name); err != nil {
				c.logger.Error("Failed to enforce Default StorageClass uniqueness",
					log.Str("trigger", sc.Name),
					log.Err(err))
			}
		}
	}
}

// applyDefaultStorageClassConfig honours the runefile
// [storage].defaultStorageClass knob:
//
//   - nil pointer: leave whatever Default state the store currently has.
//     Built-in seeding may have just installed `local` Default:true.
//   - pointer to non-empty name: ensure that named class exists and
//     carries Default:true. Returns an error if the named class is
//     missing (the operator chose a class we don't know about).
//   - pointer to empty string: explicit "no cluster default" \u2014 demote
//     every Default:true class to Default:false. Volumes with empty
//     storageClassName will then surface a clear resolution error.
//
// The uniqueness enforcer is the second pass; it demotes any
// duplicates this step might leave behind.
func (c *volumeController) applyDefaultStorageClassConfig(ctx context.Context) error {
	if c.defaultStorageClass == nil {
		return nil
	}
	target := *c.defaultStorageClass

	if target == "" {
		// Disable the cluster default entirely.
		var all []types.StorageClass
		if err := c.store.List(ctx, types.ResourceTypeStorageClass, "", &all); err != nil {
			return fmt.Errorf("list storage classes: %w", err)
		}
		for i := range all {
			if !all[i].Default {
				continue
			}
			cleared := all[i]
			cleared.Default = false
			cleared.UpdatedAt = time.Now().UTC()
			c.markSelfStorageClassUpdate(cleared.Name)
			if err := c.store.Update(ctx, types.ResourceTypeStorageClass, "", cleared.Name, &cleared); err != nil {
				return fmt.Errorf("clear default on storage class %q: %w", cleared.Name, err)
			}
			c.logger.Info("Cleared Default flag (storage.defaultStorageClass=\"\")",
				log.Str("name", cleared.Name))
		}
		return nil
	}

	// Promote the named class to Default:true.
	var sc types.StorageClass
	if err := c.store.Get(ctx, types.ResourceTypeStorageClass, "", target, &sc); err != nil {
		return fmt.Errorf("get configured default storage class %q: %w", target, err)
	}
	if sc.Default {
		return nil
	}
	sc.Default = true
	sc.UpdatedAt = time.Now().UTC()
	c.markSelfStorageClassUpdate(sc.Name)
	if err := c.store.Update(ctx, types.ResourceTypeStorageClass, "", sc.Name, &sc); err != nil {
		return fmt.Errorf("promote storage class %q to Default: %w", sc.Name, err)
	}
	c.logger.Info("Promoted storage class to Default per runefile",
		log.Str("name", sc.Name))
	return nil
}

// enforceDefaultStorageClassUniqueness ensures at most one StorageClass
// has Default:true. When `keep` is non-empty it is treated as the
// canonical Default and any other Default class is flipped to false.
// When `keep` is empty (boot path), the most-recently-updated Default
// class wins so existing-default-survives-restart is the default
// behaviour.
func (c *volumeController) enforceDefaultStorageClassUniqueness(ctx context.Context, keep string) error {
	var all []types.StorageClass
	if err := c.store.List(ctx, types.ResourceTypeStorageClass, "", &all); err != nil {
		return fmt.Errorf("list storage classes: %w", err)
	}
	var defaults []*types.StorageClass
	for i := range all {
		if all[i].Default {
			defaults = append(defaults, &all[i])
		}
	}
	if len(defaults) <= 1 {
		return nil
	}
	winner := keep
	if winner == "" {
		// Pick the most-recently-updated default; ties broken by name
		// for determinism. UpdatedAt zero values sort first so a
		// freshly-created default still wins over a zeroed one.
		var w *types.StorageClass
		for _, sc := range defaults {
			if w == nil ||
				sc.UpdatedAt.After(w.UpdatedAt) ||
				(sc.UpdatedAt.Equal(w.UpdatedAt) && sc.Name < w.Name) {
				w = sc
			}
		}
		winner = w.Name
	}
	for _, sc := range defaults {
		if sc.Name == winner {
			continue
		}
		demoted := *sc
		demoted.Default = false
		demoted.UpdatedAt = time.Now().UTC()
		c.markSelfStorageClassUpdate(demoted.Name)
		if err := c.store.Update(ctx, types.ResourceTypeStorageClass, "", demoted.Name, &demoted); err != nil {
			return fmt.Errorf("demote default storage class %q: %w", demoted.Name, err)
		}
		c.logger.Info("Demoted duplicate Default storage class",
			log.Str("name", demoted.Name),
			log.Str("winner", winner))
	}
	return nil
}

func (c *volumeController) markSelfStorageClassUpdate(name string) {
	c.internalSCUpdates.Store(name, time.Now())
}

func (c *volumeController) isSelfStorageClassUpdate(ev store.WatchEvent) bool {
	if ev.Type != store.WatchEventUpdated {
		return false
	}
	if _, ok := c.internalSCUpdates.LoadAndDelete(ev.Name); ok {
		return true
	}
	return false
}

// seedBuiltInStorageClasses idempotently creates the built-in "local"
// (Default:true) and "local-host" StorageClass resources at controller
// boot if they don't already exist. Operators can override either by
// pre-creating a class with the same name (the existence check below skips
// the seed) or by creating their own Default class (the API server's
// at-most-one invariant will then flip ours off).
func (c *volumeController) seedBuiltInStorageClasses(ctx context.Context) error {
	now := time.Now()
	builtIns := []types.StorageClass{
		{
			Name:          "local",
			Driver:        "local",
			ReclaimPolicy: types.ReclaimPolicyRetain,
			Default:       true,
			Labels:        map[string]string{"rune.io/builtin": "true"},
			CreatedAt:     now,
			UpdatedAt:     now,
		},
		{
			Name:          "local-host",
			Driver:        "local-host",
			ReclaimPolicy: types.ReclaimPolicyRetain,
			Labels:        map[string]string{"rune.io/builtin": "true"},
			CreatedAt:     now,
			UpdatedAt:     now,
		},
	}
	for i := range builtIns {
		sc := builtIns[i]
		var existing types.StorageClass
		if err := c.store.Get(ctx, types.ResourceTypeStorageClass, "", sc.Name, &existing); err == nil {
			// Already present — operator may have customised it; leave alone.
			continue
		}
		if err := c.store.Create(ctx, types.ResourceTypeStorageClass, "", sc.Name, &sc); err != nil {
			return fmt.Errorf("seed storage class %q: %w", sc.Name, err)
		}
		c.logger.Info("Seeded built-in storage class",
			log.Str("name", sc.Name),
			log.Str("driver", sc.Driver),
			log.Bool("default", sc.Default))
	}
	return nil
}

// driverFor returns a cached driver instance, building it on first use.
func (c *volumeController) driverFor(name string) (driver.Driver, error) {
	c.driverMu.RLock()
	d, ok := c.drivers[name]
	c.driverMu.RUnlock()
	if ok {
		return d, nil
	}

	c.driverMu.Lock()
	defer c.driverMu.Unlock()
	// Double-check after re-locking.
	if d, ok := c.drivers[name]; ok {
		return d, nil
	}
	cfg := c.driverConfigs[name]
	d, err := driver.New(name, cfg)
	if err != nil {
		return nil, err
	}
	c.drivers[name] = d
	return d, nil
}

// provisioned names a field a reconcile produced, for updateStatus to write
// along with the status. Only the call sites that just set one pass it.
type provisioned func(stored, vol *types.Volume)

func withHandle(stored, vol *types.Volume) { stored.Handle = vol.Handle }

func withInitializing(stored, vol *types.Volume) { stored.Initializing = vol.Initializing }

func withDriverParameters(stored, vol *types.Volume) {
	stored.DriverParameters = vol.DriverParameters
}

// keepFoundStorage marks a volume whose storage was there before it, which was
// then left on purpose. Otherwise a cast that fails, or a later delete, would
// destroy it along with the volume. A claimTemplate's delete never replaces
// retain, so that is enough there once the mark ends. The file of a declared
// volume sets its policy at every cast, so its mark stays.
func keepFoundStorage(stored, _ *types.Volume) {
	if stored.OwnReclaimPolicy() != types.ReclaimPolicyDelete {
		return // the storage outlives the volume anyway
	}
	if stored.Kept == nil {
		stored.Keep(time.Now().UTC())
		stored.Kept.Leftover, stored.Kept.Found = true, true
	}
	if stored.OwnerService != "" && stored.OwnedBy == nil {
		stored.Kept.ReclaimPolicy = types.ReclaimPolicyRetain
	}
}

// updateStatus writes the controller's status onto the volume as stored now,
// not onto vol: vol was read before a Provision that can take minutes, and
// writing it whole would undo whatever was written meanwhile, such as a
// release adopting the volume or a cast resizing it. Only the lifecycle
// fields, a defaulted StorageClassName and the fields named in also come from
// vol. On success vol is refreshed to what was stored. If vol was deleted, it
// fails as not found, also if there is a new volume with that name.
func (c *volumeController) updateStatus(ctx context.Context, vol *types.Volume, status types.VolumeStatus, reason, message string, also ...provisioned) error {
	prev := vol.Status
	var stored types.Volume
	err := c.store.UpdateFunc(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &stored, func() error {
		if !stored.CreatedAt.Equal(vol.CreatedAt) {
			return fmt.Errorf("%w: it was deleted, and there is a new one with that name", store.ErrNotFound)
		}
		status, reason, message := status, reason, message
		switch {
		case stored.StorageClassName == "":
			stored.StorageClassName = vol.StorageClassName
		case len(also) > 0 && vol.StorageClassName != "" && stored.StorageClassName != vol.StorageClassName:
			// The class changed while this reconcile provisioned under the
			// old one. Record the storage under the class whose driver made
			// it, so delete and reclaim reach that driver, and fail the
			// volume so the change is not silently half-applied.
			message = fmt.Sprintf("storage was provisioned under storage class %q, but the volume was changed to %q meanwhile; "+
				"a volume's class cannot change once it is provisioned", vol.StorageClassName, stored.StorageClassName)
			status, reason = types.VolumeStatusFailed, types.VolumeReasonStorageClassChanged
			stored.StorageClassName = vol.StorageClassName
		}
		stored.Status = status
		stored.StatusReason = reason
		stored.Message = message
		stored.UpdatedAt = time.Now().UTC()
		for _, set := range also {
			set(&stored, vol)
		}
		return nil
	}, store.WithSource(store.EventSourceVolumeController))
	if err != nil {
		return fmt.Errorf("update volume %s/%s: %w", vol.Namespace, vol.Name, err)
	}
	*vol = stored
	// Emit an event when the lifecycle phase actually changes —
	// no-op transitions (re-asserting the same status) shouldn't
	// flood the event log, and the recorder's fold would collapse
	// them anyway. RUNE-126 Phase 2.
	if prev != vol.Status {
		c.emit(eventLevelForVolumeStatus(vol.Status), vol, vol.StatusReason, vol.Message)
	}
	return nil
}

// SetEventLog wires the persisted event log (RUNE-126 Phase 2). Nil-safe.
func (c *volumeController) SetEventLog(eventLog events.EventLog) {
	c.events = eventLog
}

// emit records one event for the volume. Fire-and-forget.
func (c *volumeController) emit(level types.EventLevel, vol *types.Volume, reason, message string) {
	if c.events == nil || vol == nil {
		return
	}
	if err := c.events.Emit(context.Background(), types.Event{
		Namespace: vol.Namespace,
		Kind:      "Volume",
		Name:      vol.Name,
		UID:       vol.ID,
		Level:     level,
		Reason:    reason,
		Message:   message,
	}); err != nil {
		c.logger.Warn("Failed to emit volume event",
			log.Str("volume", vol.Name), log.Err(err))
	}
}

// eventLevelForVolumeStatus maps the new lifecycle phase to an event
// severity: terminal failures are ERR, normal lifecycle is INFO.
func eventLevelForVolumeStatus(s types.VolumeStatus) types.EventLevel {
	switch s {
	case types.VolumeStatusFailed, types.VolumeStatusStalled:
		return types.EventLevelError
	}
	return types.EventLevelInfo
}

// markFailed transitions a volume to Failed. Distinct from updateStatus
// only so the call sites read clearly.
func (c *volumeController) markFailed(ctx context.Context, vol *types.Volume, reason, message string) error {
	c.logger.Error("Volume marked failed",
		log.Str("namespace", vol.Namespace),
		log.Str("name", vol.Name),
		log.Str("reason", reason),
		log.Str("message", message))
	return c.updateStatus(ctx, vol, types.VolumeStatusFailed, reason, message)
}

// isSelfUpdate reports the controller's own status writes, which carry
// their source on the event itself. Unlike a per-key marker this cannot
// swallow someone else's write to the same volume, and nothing is left
// behind when a write fails.
func (c *volumeController) isSelfUpdate(ev store.WatchEvent) bool {
	return ev.Type == store.WatchEventUpdated && ev.Source == store.EventSourceVolumeController
}

func volumeKey(ns, name string) string { return ns + "/" + name }

// restoreFromSnapshot resolves the snapshot referenced by ref
// ("<namespace>/<name>"), validates it belongs to the same driver as the
// target volume, and invokes Driver.RestoreFromSnapshot.
func (c *volumeController) restoreFromSnapshot(
	ctx context.Context,
	target *types.Volume,
	class *types.StorageClass,
	merged map[string]string,
	ref string,
	d driver.Driver,
) (driver.VolumeHandle, error) {
	ns, name := splitNamespacedRef(ref)
	if ns == "" || name == "" {
		return "", fmt.Errorf("invalid restoreFromSnapshot reference %q (want <namespace>/<name>)", ref)
	}
	var snap types.Snapshot
	if err := c.store.Get(ctx, types.ResourceTypeSnapshot, ns, name, &snap); err != nil {
		return "", fmt.Errorf("get snapshot %s/%s: %w", ns, name, err)
	}
	if snap.Phase != types.SnapshotPhaseReady {
		return "", fmt.Errorf("snapshot %s/%s is in phase %q (must be Ready)", ns, name, snap.Phase)
	}
	if snap.Driver != "" && snap.Driver != class.Driver {
		return "", fmt.Errorf("snapshot %s/%s belongs to driver %q but target storage class uses %q",
			ns, name, snap.Driver, class.Driver)
	}
	sizeBytes, err := volumeSizeBytes(target)
	if err != nil {
		return "", err
	}
	resolved, err := driverparams.Resolve(ctx, merged, target.Namespace, c.secretLookup)
	if err != nil {
		return "", fmt.Errorf("restoreFromSnapshot: resolve driver parameters: %w", err)
	}
	opctx := driver.OpContext{
		StorageClass: class,
		Volume:       target,
		Parameters:   resolved,
	}
	handle, err := d.RestoreFromSnapshot(ctx, opctx, driver.RestoreRequest{
		Source:       &snap,
		SourceHandle: driver.SnapshotHandle(snap.Handle),
		SizeBytes:    sizeBytes,
		CheckDisk:    store.DiskGuardOf(c.store).CheckCopy,
	})
	if err == nil && snap.Message != "" {
		c.emit(types.EventLevelWarn, target, snap.Reason, snap.Message)
	}
	return handle, err
}

// volumeSizeBytes parses Volume.Size into an int64 byte count for the
// driver layer. The empty string is allowed (returns 0) so drivers that
// don't care about size — host-path bind mounts, the `local` driver —
// keep working without a controller-side requirement to declare one.
// Drivers that need a non-zero size, like `do-volume`, validate
// internally and surface a clear error to the operator.
//
// Accepts the same string forms ParseMemory does: Kubernetes-quantity
// PascalCase units (Ki/Mi/Gi/Ti/Pi/Ei), decimal SI (K/M/G/T/P/E), and
// unitless integers (interpreted as bytes, matching the Quantity spec).
func volumeSizeBytes(vol *types.Volume) (int64, error) {
	if vol == nil || vol.Size == "" {
		return 0, nil
	}
	n, err := types.ParseMemory(vol.Size)
	if err != nil {
		return 0, fmt.Errorf("volume %s/%s: invalid size %q: %w", vol.Namespace, vol.Name, vol.Size, err)
	}
	if n < 0 {
		return 0, fmt.Errorf("volume %s/%s: size %q parses to a negative byte count", vol.Namespace, vol.Name, vol.Size)
	}
	return n, nil
}

// splitNamespacedRef parses "<namespace>/<name>" into its parts. Returns
// empty strings if the input isn't well-formed.
func splitNamespacedRef(ref string) (string, string) {
	for i := 0; i < len(ref); i++ {
		if ref[i] == '/' {
			return ref[:i], ref[i+1:]
		}
	}
	return "", ""
}

// mergeParameters layers Volume.Parameters on top of StorageClass.Parameters,
// matching the design's "user-supplied wins for the same key" rule.
func mergeParameters(class, vol map[string]string) map[string]string {
	out := make(map[string]string, len(class)+len(vol))
	for k, v := range class {
		out[k] = v
	}
	for k, v := range vol {
		out[k] = v
	}
	return out
}

// reclaimParameters builds the Parameters map for OpContext during a
// reclaim Delete. Resolution order:
//
//  1. Live class still around → merge(class.Parameters, vol.Parameters).
//     User-driven overrides on the volume win over class defaults, same
//     as the Provision path.
//  2. Class gone (orphan reclaim) but the volume carries a
//     DriverParameters snapshot taken at Provision time → use that
//     merged with the volume's live Parameters so post-provision overrides
//     still apply. Drivers like do-volume need region / auth refs here.
//  3. Neither → volume-local Parameters only. Best-effort; drivers
//     that strictly require class config fail with their own error,
//     and the operator can break the bind by hand.
//
// See RUNE-200 PR 2.
func reclaimParameters(class *types.StorageClass, vol *types.Volume) map[string]string {
	if vol == nil {
		return map[string]string{}
	}
	if class != nil {
		return mergeParameters(class.Parameters, vol.Parameters)
	}
	if len(vol.DriverParameters) > 0 {
		return mergeParameters(vol.DriverParameters, vol.Parameters)
	}
	return mergeParameters(nil, vol.Parameters)
}

// copyStringMap returns an independent copy of m so the caller can stash
// it without worrying about subsequent mutations to the source.
func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

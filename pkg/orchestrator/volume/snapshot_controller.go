package volume

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/storage/driverparams"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// SnapshotController owns the lifecycle of Snapshot resources: it
// watches the store, resolves the source Volume + StorageClass +
// driver, drives Pending → Creating → Ready, and on Deleting calls
// Driver.DeleteSnapshot before removing the row.
//
// Introduced in RUNE-071 (Slice 10a).
type SnapshotController interface {
	Start(ctx context.Context) error
	Stop() error
}

// SnapshotOptions configures the controller.
type SnapshotOptions struct {
	Store         store.Store
	Logger        log.Logger
	DriverConfigs map[string]map[string]any

	// SecretLookup resolves `secret:...` references inside the
	// merged driver parameters before Snapshot / DeleteSnapshot
	// calls. See RUNE-200 PR 3 and pkg/storage/driverparams.
	SecretLookup driverparams.SecretLookup
}

type snapshotController struct {
	store         store.Store
	logger        log.Logger
	driverConfigs map[string]map[string]any
	secretLookup  driverparams.SecretLookup

	driverMu sync.RWMutex
	drivers  map[string]driver.Driver

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewSnapshotController constructs a SnapshotController.
func NewSnapshotController(opts SnapshotOptions) (SnapshotController, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("snapshot controller: store is required")
	}
	if opts.Logger == nil {
		return nil, fmt.Errorf("snapshot controller: logger is required")
	}
	return &snapshotController{
		store:         opts.Store,
		logger:        opts.Logger.WithComponent("snapshot-controller"),
		driverConfigs: opts.DriverConfigs,
		secretLookup:  opts.SecretLookup,
		drivers:       make(map[string]driver.Driver),
	}, nil
}

func (c *snapshotController) Start(ctx context.Context) error {
	c.ctx, c.cancel = store.WithCancelWaitingForDisk(ctx)
	watchCh, err := c.store.Watch(c.ctx, types.ResourceTypeSnapshot, "")
	if err != nil {
		return fmt.Errorf("snapshot controller: watch: %w", err)
	}
	c.wg.Add(1)
	go c.run(watchCh)
	c.logger.Info("Snapshot controller started")
	return nil
}

func (c *snapshotController) Stop() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.wg.Wait()
	c.logger.Info("Snapshot controller stopped")
	return nil
}

func (c *snapshotController) run(initial <-chan store.WatchEvent) {
	defer c.wg.Done()
	c.resume(c.ctx)
	watchCh := initial
	for {
		select {
		case <-c.ctx.Done():
			return
		case ev, ok := <-watchCh:
			if !ok {
				next, err := c.store.Watch(c.ctx, types.ResourceTypeSnapshot, "")
				if err != nil {
					if errors.Is(c.ctx.Err(), context.Canceled) {
						return
					}
					c.logger.Error("Snapshot watch restart failed", log.Err(err))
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
				c.logger.Error("Snapshot event handling failed",
					log.Str("namespace", ev.Namespace),
					log.Str("name", ev.Name),
					log.Str("type", string(ev.Type)),
					log.Err(err))
			}
		}
	}
}

// resume lets the drivers remove what was cut off when runed stopped, and goes
// on with deletions.
func (c *snapshotController) resume(ctx context.Context) {
	var snaps []types.Snapshot
	if err := c.store.ListAll(ctx, types.ResourceTypeSnapshot, &snaps); err != nil {
		c.logger.Error("Failed to look for unfinished snapshots", log.Err(err))
		return
	}
	c.cleanUp(ctx, snaps)
	for _, snap := range snaps {
		if snap.Phase != types.SnapshotPhaseDeleting {
			continue
		}
		if err := c.takeUp(ctx, snap.Namespace, snap.Name); err != nil {
			c.logger.Error("Failed to go on with deleting a snapshot",
				log.Str("namespace", snap.Namespace), log.Str("name", snap.Name), log.Err(err))
		}
	}
}

// cleanUp finds the drivers through the records, as an interrupted snapshot has one.
func (c *snapshotController) cleanUp(ctx context.Context, snaps []types.Snapshot) {
	done := make(map[string]bool)
	for _, snap := range snaps {
		if done[snap.Driver] {
			continue
		}
		done[snap.Driver] = true
		if cleaner, ok := c.cleanerFor(snap.Driver); ok {
			if err := cleaner.CleanUpSnapshots(ctx); err != nil {
				c.logger.Error("Failed to remove unfinished snapshots", log.Str("driver", snap.Driver), log.Err(err))
			}
		}
	}
}

func (c *snapshotController) cleanerFor(name string) (driver.SnapshotCleaner, bool) {
	if name == "" {
		return nil, false
	}
	d, err := c.driverFor(name)
	if err != nil {
		return nil, false
	}
	cleaner, ok := d.(driver.SnapshotCleaner)
	return cleaner, ok
}

func (c *snapshotController) handle(ctx context.Context, ev store.WatchEvent) error {
	switch ev.Type {
	case store.WatchEventCreated, store.WatchEventUpdated:
		return c.takeUp(ctx, ev.Namespace, ev.Name)
	case store.WatchEventDeleted:
		// Two-phase delete is the controller-driven path (DeleteSnapshot
		// flips Phase=Deleting and the controller does the driver call,
		// then deletes the row itself). Any other DELETE means that the
		// snapshot itself stays.
		return nil
	default:
		return nil
	}
}

// takeUp acts on the snapshot as stored now, as the volume controller does: an
// event queued behind a long driver call carries a phase that may already have
// moved on.
func (c *snapshotController) takeUp(ctx context.Context, namespace, name string) error {
	var live types.Snapshot
	if err := c.store.Get(ctx, types.ResourceTypeSnapshot, namespace, name, &live); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("re-read snapshot %s/%s: %w", namespace, name, err)
	}
	return c.reconcile(ctx, &live)
}

func (c *snapshotController) reconcile(ctx context.Context, snap *types.Snapshot) error {
	switch snap.Phase {
	case "", types.SnapshotPhasePending:
		return c.create(ctx, snap)
	case types.SnapshotPhaseDeleting:
		return c.delete(ctx, snap)
	default:
		return nil
	}
}

func (c *snapshotController) create(ctx context.Context, snap *types.Snapshot) error {
	// Resolve the source Volume.
	var src types.Volume
	if err := c.store.Get(ctx, types.ResourceTypeVolume, snap.Namespace, snap.SourceVolume, &src); err != nil {
		return c.markFailed(ctx, snap, "SourceVolumeMissing",
			fmt.Sprintf("source volume %s/%s not found: %v", snap.Namespace, snap.SourceVolume, err))
	}
	if src.Handle == "" {
		return c.markFailed(ctx, snap, "SourceVolumeNotProvisioned",
			fmt.Sprintf("source volume %s/%s has no handle (status=%s)", snap.Namespace, snap.SourceVolume, src.Status))
	}
	// Resolve the StorageClass + driver.
	className := src.StorageClassName
	if className == "" {
		return c.markFailed(ctx, snap, "StorageClassMissing",
			"source volume has empty storageClassName")
	}
	var class types.StorageClass
	if err := c.store.Get(ctx, types.ResourceTypeStorageClass, "", className, &class); err != nil {
		return c.markFailed(ctx, snap, "StorageClassMissing",
			fmt.Sprintf("get storage class %q: %v", className, err))
	}
	d, err := c.driverFor(class.Driver)
	if err != nil {
		return c.markFailed(ctx, snap, "DriverUnavailable", err.Error())
	}
	if !d.Capabilities().Snapshots {
		return c.markFailed(ctx, snap, "SnapshotsUnsupported",
			fmt.Sprintf("driver %q does not support snapshots", class.Driver))
	}
	if snap.Driver == "" {
		snap.Driver = class.Driver
	}
	// Mark Creating before the call so an operator watching the
	// resource sees the transition even on a long-running snapshot.
	if err := c.saveCreate(ctx, snap, types.SnapshotPhaseCreating, "", ""); err != nil {
		return err
	}
	if snap.Phase == types.SnapshotPhaseDeleting {
		return nil
	}
	resolved, err := driverparams.Resolve(ctx, mergeParameters(class.Parameters, src.Parameters), src.Namespace, c.secretLookup)
	if err != nil {
		return c.markFailed(ctx, snap, "InvalidParameters", err.Error())
	}
	opctx := driver.OpContext{
		StorageClass: &class,
		Volume:       &src,
		Parameters:   resolved,
	}
	reason, message := "", ""
	handle, err := d.Snapshot(ctx, opctx, driver.SnapshotRequest{
		Handle:   driver.VolumeHandle(src.Handle),
		Snapshot: snap,
		Note:     func(r, m string) { reason, message = r, m },
		LeftOut: func(files int) {
			c.logger.Warn("Snapshot leaves out pipes, sockets and devices",
				log.Str("namespace", snap.Namespace), log.Str("name", snap.Name), log.Int("files", files))
		},
		CheckDisk: store.DiskGuardOf(c.store).CheckCopy,
	})
	if err != nil {
		return c.markFailed(ctx, snap, "SnapshotFailed", err.Error())
	}
	snap.Handle = string(handle)
	err = c.saveCreate(ctx, snap, types.SnapshotPhaseReady, reason, message)
	if errors.Is(err, store.ErrNotFound) {
		c.logger.Warn("Snapshot has no record any more, and stays where it is",
			log.Str("namespace", snap.Namespace), log.Str("name", snap.Name),
			log.Str("driver", snap.Driver), log.Str("handle", snap.Handle))
		return nil
	}
	return err
}

func (c *snapshotController) delete(ctx context.Context, snap *types.Snapshot) error {
	if snap.Handle == "" || snap.Driver == "" {
		if cleaner, ok := c.cleanerFor(snap.Driver); ok {
			other, err := cleaner.DeleteFailedSnapshot(ctx, snap)
			if err != nil {
				return c.deleteFailed(ctx, snap, "DeleteSnapshotFailed", err)
			}
			if other != "" {
				c.logger.Warn("Another snapshot of this name, without a record, stays where it is",
					log.Str("namespace", snap.Namespace), log.Str("name", snap.Name), log.Str("path", other))
			}
		}
		return c.removeRow(ctx, snap)
	}
	d, err := c.driverFor(snap.Driver)
	if err != nil {
		return c.deleteFailed(ctx, snap, "DriverUnavailable", err)
	}
	// Best-effort context build. snapshotOpContext walks the source
	// volume + class fallback chain (live class → volume snapshot →
	// volume-only). The resulting Parameters map carries unresolved
	// secret refs; resolve them now so the driver sees plaintext.
	opctx := c.snapshotOpContext(ctx, snap)
	resolved, err := driverparams.Resolve(ctx, opctx.Parameters, snap.Namespace, c.secretLookup)
	if err != nil {
		return c.deleteFailed(ctx, snap, "InvalidParameters", err)
	}
	opctx.Parameters = resolved
	opctx.Snapshot = snap
	if err := d.DeleteSnapshot(ctx, opctx, driver.SnapshotHandle(snap.Handle)); err != nil {
		return c.deleteFailed(ctx, snap, "DeleteSnapshotFailed", err)
	}
	return c.removeRow(ctx, snap)
}

// snapshotOpContext builds an OpContext for snapshot-scoped operations
// (today: DeleteSnapshot). It attempts to resolve the source Volume +
// StorageClass for the best-possible Parameters map; on either lookup
// failure it returns an OpContext with the nil class / volume so the
// driver still has a well-formed value to read from. Drivers that
// require class context for snapshot ops are responsible for failing
// with a clear error.
func (c *snapshotController) snapshotOpContext(ctx context.Context, snap *types.Snapshot) driver.OpContext {
	opctx := driver.OpContext{Parameters: map[string]string{}}
	var src types.Volume
	if err := c.store.Get(ctx, types.ResourceTypeVolume, snap.Namespace, snap.SourceVolume, &src); err == nil {
		opctx.Volume = &src
		if src.StorageClassName != "" {
			var class types.StorageClass
			if err := c.store.Get(ctx, types.ResourceTypeStorageClass, "", src.StorageClassName, &class); err == nil {
				opctx.StorageClass = &class
				opctx.Parameters = mergeParameters(class.Parameters, src.Parameters)
				return opctx
			}
		}
		// StorageClass gone (or never named). Fall back to the
		// DriverParameters snapshot the controller stamped on the
		// source volume at Provision time, mirroring the reclaim
		// fall-back. See RUNE-200 PR 2.
		if len(src.DriverParameters) > 0 {
			opctx.Parameters = mergeParameters(src.DriverParameters, src.Parameters)
		} else {
			opctx.Parameters = mergeParameters(nil, src.Parameters)
		}
	}
	return opctx
}

func (c *snapshotController) removeRow(ctx context.Context, snap *types.Snapshot) error {
	var stored types.Snapshot
	err := c.store.DeleteFunc(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, &stored, func() error {
		return isStill(&stored, snap)
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("delete snapshot %s/%s: %w", snap.Namespace, snap.Name, err)
	}
	c.logger.Info("Snapshot removed",
		log.Str("namespace", snap.Namespace),
		log.Str("name", snap.Name),
		log.Str("driver", snap.Driver))
	return nil
}

func (c *snapshotController) driverFor(name string) (driver.Driver, error) {
	c.driverMu.RLock()
	d, ok := c.drivers[name]
	c.driverMu.RUnlock()
	if ok {
		return d, nil
	}
	c.driverMu.Lock()
	defer c.driverMu.Unlock()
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

// isStill returns store.ErrNotFound if snap's record is gone and there is a new
// one under its name.
func isStill(stored, snap *types.Snapshot) error {
	if stored.ID != snap.ID {
		return store.ErrNotFound
	}
	return nil
}

// save changes the stored snapshot, and leaves snap as it is stored then.
func (c *snapshotController) save(ctx context.Context, snap *types.Snapshot, change func(stored *types.Snapshot)) error {
	var stored types.Snapshot
	err := c.store.UpdateFunc(ctx, types.ResourceTypeSnapshot, snap.Namespace, snap.Name, &stored, func() error {
		if err := isStill(&stored, snap); err != nil {
			return err
		}
		stored.UpdatedAt = time.Now().UTC()
		change(&stored)
		return nil
	}, store.WithSource(store.EventSourceSnapshotController))
	if err != nil {
		return fmt.Errorf("update snapshot %s/%s: %w", snap.Namespace, snap.Name, err)
	}
	*snap = stored
	return nil
}

// saveCreate saves a step of taking the snapshot. If someone deleted it
// meanwhile, it stays Deleting: that event is still to come, and needs the handle.
func (c *snapshotController) saveCreate(ctx context.Context, snap *types.Snapshot, phase types.SnapshotPhase, reason, message string) error {
	return c.save(ctx, snap, func(stored *types.Snapshot) {
		stored.Handle, stored.Driver = snap.Handle, snap.Driver
		if stored.Phase != types.SnapshotPhaseDeleting {
			stored.Phase, stored.Reason, stored.Message = phase, reason, message
		}
	})
}

func (c *snapshotController) markFailed(ctx context.Context, snap *types.Snapshot, reason, message string) error {
	c.logFailed(snap, reason, message)
	return c.saveCreate(ctx, snap, types.SnapshotPhaseFailed, reason, message)
}

func (c *snapshotController) deleteFailed(ctx context.Context, snap *types.Snapshot, reason string, err error) error {
	message := fmt.Sprintf("%v (to drop only Rune's record: rune snapshot delete %s -n %s --abandon-storage)", err, snap.Name, snap.Namespace)
	c.logFailed(snap, reason, message)
	err = c.save(ctx, snap, func(stored *types.Snapshot) {
		stored.Phase, stored.Reason, stored.Message = types.SnapshotPhaseFailed, reason, message
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil // someone did just that
	}
	return err
}

func (c *snapshotController) logFailed(snap *types.Snapshot, reason, message string) {
	c.logger.Error("Snapshot marked failed",
		log.Str("namespace", snap.Namespace),
		log.Str("name", snap.Name),
		log.Str("reason", reason),
		log.Str("message", message))
}

// isSelfUpdate reports the controller's own writes by the source they
// carry on the event, as the volume controller does.
func (c *snapshotController) isSelfUpdate(ev store.WatchEvent) bool {
	return ev.Type == store.WatchEventUpdated && ev.Source == store.EventSourceSnapshotController
}

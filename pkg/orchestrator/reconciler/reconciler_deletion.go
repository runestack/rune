package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// reconcileDeletion drives Kubernetes-style foreground deletion for a
// tombstoned service (RFC #129 Phase 4). It runs on the single-writer reconcile
// workqueue, so it never races another reconcile of the same service.
//
// The service's Finalizers list is the ordered work remaining
// (instance-cleanup, then, iff the service had claimTemplate volumes,
// volume-cleanup, or volume-release to keep them). Each finalizer is popped
// only after its work is fully done; when the list is empty the record is
// removed — the terminal transition. Because
// the tombstone + finalizer list are PERSISTED, an interrupted teardown resumes
// on the next reconcile (boot enqueue-all, the 30s resync, or the instance
// watch firing as instances vanish) with no separate recovery path. Removing
// the record only when finalizers are empty is what makes it provably outlive
// its instances and volumes, so orphans are impossible by construction.
func (r *Reconciler) reconcileDeletion(ctx context.Context, service *types.Service) error {
	ns, name := service.Namespace, service.Name

	var fins []types.FinalizerType
	if service.Metadata != nil {
		fins = service.Metadata.Finalizers
	}

	// Terminal: all finalizers cleared → remove the record. This is the SOLE
	// service-record remover in the system.
	if len(fins) == 0 {
		r.markDeletionOpCompleted(ctx, service)
		// Checked again in the delete's transaction: a release rollback can
		// lift a teardown its own prune started, after service was read. One
		// started over since has cleanup of its own to run first.
		var fresh types.Service
		changed := false
		if err := r.store.DeleteFunc(ctx, types.ResourceTypeService, ns, name, &fresh, func() error {
			changed = fresh.Metadata == nil || fresh.Metadata.DeletionTimestamp == nil || len(fresh.Metadata.Finalizers) > 0
			if changed {
				return store.ErrSkipUpdate
			}
			return nil
		}); err != nil {
			return fmt.Errorf("failed to remove tombstoned service record %s/%s: %w", ns, name, err)
		}
		if changed {
			r.logger.Info("Service teardown changed before its record was removed; keeping it",
				log.Str("service", name), log.Str("namespace", ns))
			r.Enqueue(ns, name)
			return nil
		}
		r.logger.Info("Service teardown complete; record removed",
			log.Str("service", name), log.Str("namespace", ns))
		return nil
	}

	// Process the head of the ordered finalizer list.
	switch fins[0] {
	case types.FinalizerTypeInstanceCleanup:
		r.setDeletionOpStatus(ctx, service, types.DeletionOperationStatusDeletingInstances)
		done, err := r.cleanupServiceInstances(ctx, service)
		if err != nil {
			return err // requeue with backoff
		}
		if !done {
			// Instances still terminating. Self-enqueue so teardown progresses
			// promptly without depending on an instance-delete watch event
			// (which we may filter or miss); the queue coalesces duplicates.
			r.Enqueue(ns, name)
			return nil
		}
	case types.FinalizerTypeVolumeCleanup:
		r.setDeletionOpStatus(ctx, service, types.DeletionOperationStatusRunningFinalizers)
		if err := r.cleanupServiceVolumes(ctx, service, false); err != nil {
			return err // requeue; volumes must be reclaimed before the record is removed (#124)
		}
	case types.FinalizerTypeVolumeRelease:
		r.setDeletionOpStatus(ctx, service, types.DeletionOperationStatusRunningFinalizers)
		if err := r.cleanupServiceVolumes(ctx, service, true); err != nil {
			return err
		}
	default:
		// Unknown finalizer: drop it so a bad value can't wedge teardown forever.
		r.logger.Warn("Dropping unknown service finalizer",
			log.Str("service", name), log.Str("namespace", ns),
			log.Str("finalizer", string(fins[0])))
	}

	// Pop the completed finalizer atomically, guarded so a concurrent/retried
	// run never pops twice or skips one.
	head := fins[0]
	var fresh types.Service
	if err := r.store.UpdateFunc(ctx, types.ResourceTypeService, ns, name, &fresh, func() error {
		if fresh.Metadata == nil || len(fresh.Metadata.Finalizers) == 0 {
			return store.ErrSkipUpdate
		}
		if fresh.Metadata.Finalizers[0] != head {
			return store.ErrSkipUpdate // someone else already advanced it
		}
		fresh.Metadata.Finalizers = fresh.Metadata.Finalizers[1:]
		return nil
	}, store.WithOrchestrator()); err != nil {
		return fmt.Errorf("failed to advance finalizers for %s/%s: %w", ns, name, err)
	}

	// Drive the next finalizer (or the terminal record delete) without waiting
	// for the resync tick.
	r.Enqueue(ns, name)
	return nil
}

// cleanupServiceInstances stops and removes every instance of the service.
// Ported from InstanceCleanupFinalizer.Execute, driven by reconcile. It reports
// done=true only when zero live instances remain, so the finalizer is popped
// only once the service is genuinely instance-free. Every step is best-effort
// and idempotent: a crash between StopInstance and store.Delete is repaired on
// the next pass.
func (r *Reconciler) cleanupServiceInstances(ctx context.Context, service *types.Service) (bool, error) {
	var instances []types.Instance
	if err := r.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &instances); err != nil {
		return false, fmt.Errorf("failed to list instances for %s/%s: %w", service.Namespace, service.Name, err)
	}

	mine := make([]*types.Instance, 0, len(instances))
	for i := range instances {
		if instances[i].ServiceName == service.Name {
			mine = append(mine, &instances[i])
		}
	}
	if len(mine) == 0 {
		return true, nil // instance-cleanup complete
	}

	r.logger.Info("Tearing down service instances",
		log.Str("service", service.Name),
		log.Str("namespace", service.Namespace),
		log.Int("count", len(mine)))

	// Withdraw every instance from the dataplane in one publish and take a
	// single shared drain window (RUNE-042 §4) — the per-instance
	// StopInstance/DeleteInstance calls below then see Terminating and skip
	// their own drains, so deleting a scale-N service costs one window, not N.
	r.instanceController.WithdrawServiceInstances(ctx, service, mine)

	removed := 0
	for _, inst := range mine {
		if err := r.instanceController.StopInstance(ctx, inst); err != nil {
			r.logger.Warn("Failed to stop instance during teardown",
				log.Str("instance", inst.ID), log.Err(err))
		}
		if err := r.instanceController.DeleteInstance(ctx, inst); err != nil {
			r.logger.Warn("Failed to delete instance during teardown",
				log.Str("instance", inst.ID), log.Err(err))
		}
		r.healthController.RemoveInstance(inst.ID)
		// Hard-remove the record. A failed container stop leaves a runner
		// orphan that cleanUpOrphanedInstances reaps; it must not block the
		// service record from converging to instance-free.
		if err := r.store.Delete(ctx, types.ResourceTypeInstance, service.Namespace, inst.ID); err != nil {
			r.logger.Warn("Failed to remove instance record during teardown",
				log.Str("instance", inst.ID), log.Err(err))
			continue
		}
		removed++
	}

	// store.Delete is synchronous, so re-list to confirm convergence within
	// THIS pass — done as soon as no records remain, without waiting for a
	// second reconcile. (If a delete failed above, `removed < len(mine)` and
	// the re-list still reflects reality.)
	if removed == len(mine) {
		return true, nil
	}
	var remaining []types.Instance
	if err := r.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &remaining); err != nil {
		return false, nil // couldn't confirm; caller self-enqueues to retry
	}
	for i := range remaining {
		if remaining[i].ServiceName == service.Name {
			return false, nil // some records still linger; retry next pass
		}
	}
	return true, nil
}

// cleanupServiceVolumes unbinds and deletes the service's owned claimTemplate
// volumes. Ported from VolumeCleanupFinalizer.Execute, with one deliberate
// hardening: it returns an error if any OWNED volume row could not be deleted,
// so the finalizer is NOT popped and the service record is NOT removed until the
// volume is actually gone. The old finalizer was best-effort because the
// store-orphan sweep + reclaimOrphanInstanceVolumes caught leaks; those safety
// nets are being retired, so volume reclaim must be authoritative here (the
// #124 leak class).
//
// A volume that is kept is only unbound. With keep, all owned ones are marked as
// that first, and otherwise those that another service needs.
func (r *Reconciler) cleanupServiceVolumes(ctx context.Context, service *types.Service, keep bool) error {
	owner := fmt.Sprintf("%s/%s", service.Namespace, service.Name)

	var vols []types.Volume
	if err := r.store.List(ctx, types.ResourceTypeVolume, service.Namespace, &vols); err != nil {
		return fmt.Errorf("failed to list volumes in %q: %w", service.Namespace, err)
	}

	claims, others, err := r.volumeUsersFor(ctx, service)
	if err != nil {
		return err
	}

	var pass volumeCleanupPass
	for i := range vols {
		v := &vols[i]
		if claims[v.BoundClaim] || v.OwnerService == owner {
			if stop, err := r.cleanupServiceVolume(ctx, service, v, keep, others, &pass); stop || err != nil {
				return err
			}
		}
	}

	r.logger.Info("Service volume cleanup pass",
		log.Str("service", service.Name),
		log.Str("namespace", service.Namespace),
		log.Int("unbound", pass.unbound), log.Int("deleted", pass.deleted))

	// Waiting on another service is the one teardown stall an operator can
	// act on, so it goes on the service where `rune get` shows it.
	wait := ""
	if len(pass.inUse) > 0 {
		wait = strings.Join(pass.inUse, "; ") + ". Stop that instance, or delete with --abandon-finalizers to leave the volume behind"
		pass.errs = append(pass.errs, errors.New(wait))
	}
	r.setTeardownWait(ctx, service, wait)

	if len(pass.errs) > 0 {
		// Do NOT pop the finalizer: retry until every owned volume is gone.
		return fmt.Errorf("owned volume cleanup incomplete for %s: %w", owner, errors.Join(pass.errs...))
	}
	return nil
}

// volumeUsersFor returns the claims of service's own instances, which a volume
// may still point at although they are gone, and every other instance, in every
// namespace: one may share a volume, and unbinding it would unmount it under
// that instance.
func (r *Reconciler) volumeUsersFor(ctx context.Context, service *types.Service) (claims map[string]bool, others []types.Instance, err error) {
	var all []types.Instance
	if err := r.store.ListAll(ctx, types.ResourceTypeInstance, &all); err != nil {
		return nil, nil, fmt.Errorf("failed to list instances to check volume users: %w", err)
	}
	claims = map[string]bool{}
	for _, in := range all {
		if in.ServiceName == service.Name && types.NS(in.Namespace) == types.NS(service.Namespace) {
			claims[service.Namespace+"/"+in.Name] = true
		} else {
			others = append(others, in)
		}
	}
	return claims, others, nil
}

// volumeCleanupPass is what one pass over a service's volumes did and met.
type volumeCleanupPass struct {
	unbound, deleted int
	// inUse says who still uses an owned volume that is to be deleted.
	inUse []string
	errs  []error
	// mayDelete is set once the service records that its volumes go.
	mayDelete bool
}

// cleanupServiceVolume unbinds v from a service that is being torn down, and
// deletes it if the service owns it and it isn't kept on purpose. It returns
// stop if the teardown was lifted, so that no volume may be touched any more.
func (r *Reconciler) cleanupServiceVolume(ctx context.Context, service *types.Service, v *types.Volume, keep bool, others []types.Instance, pass *volumeCleanupPass) (stop bool, err error) {
	owned := v.MadeBy(service.Namespace + "/" + service.Name)
	if owned {
		if err := r.keepIfNeeded(ctx, v, keep); err != nil {
			pass.errs = append(pass.errs, err)
			return false, nil
		}
	}

	// Unbinding or deleting a volume another service's instance uses
	// would unmount it under that instance, so it stays as it is.
	if users := types.VolumeUsers(*v, others, ""); len(users) > 0 {
		u := users[0]
		r.logger.Info("Leaving volume in place: another instance still uses it",
			log.Str("volume", v.Name), log.Str("instance", u.Namespace+"/"+u.Name))
		if owned && v.Kept == nil {
			pass.inUse = append(pass.inUse, fmt.Sprintf("volume %s/%s still in use by instance %s/%s of service %s",
				v.Namespace, v.Name, u.Namespace, u.Name, u.ServiceName))
		}
		return false, nil
	}

	released, moved, touched := r.releaseVolumeBinding(ctx, v)
	if released {
		pass.unbound++
	}
	if touched {
		// Same binding, but written since it was listed: a bind that
		// shares the volume writes it, and may bring a user not checked.
		pass.errs = append(pass.errs, fmt.Errorf("volume %s changed during teardown; retrying", v.Name))
		return false, nil
	}
	if moved {
		// Bound since it was listed; its users were not checked.
		if owned {
			pass.errs = append(pass.errs, fmt.Errorf("volume %s was bound during teardown; retrying", v.Name))
		}
		return false, nil
	}

	// Delete owned (claimTemplate) volume rows. `claim:` volumes, and those a
	// release declares, are retained.
	if !owned || v.Kept != nil {
		return false, nil
	}
	return r.deleteOwnedVolume(ctx, service, v, pass)
}

// deleteOwnedVolume deletes v once the service records that its volumes go. It
// returns stop if the teardown was lifted before that.
func (r *Reconciler) deleteOwnedVolume(ctx context.Context, service *types.Service, v *types.Volume, pass *volumeCleanupPass) (stop bool, err error) {
	if !pass.mayDelete {
		if pass.mayDelete, err = r.beginDeletingVolumes(ctx, service); err != nil || !pass.mayDelete {
			return true, err
		}
	}
	gone, err := r.deleteVolumeOf(ctx, v)
	if err != nil {
		pass.errs = append(pass.errs, fmt.Errorf("delete owned volume %s: %w", v.Name, err))
		return false, nil
	}
	if gone {
		pass.deleted++
	}
	// The VolumeController's delete-watch runs the ReclaimPolicy
	// (Retain/Delete→driver) asynchronously.
	return false, nil
}

// keepIfNeeded marks v, which its service made, as kept if keep says so or
// another service needs it. That one's instances may come and go.
func (r *Reconciler) keepIfNeeded(ctx context.Context, v *types.Volume, keep bool) error {
	if keep {
		return r.keepVolume(ctx, v, false)
	}
	if v.Kept != nil {
		return nil
	}
	// A full disk can hold up the delete for a long time, so wait before looking.
	if err := store.DiskGuardOf(r.store).AwaitWrite(ctx); err != nil {
		return err
	}
	user, err := r.serviceNeeding(ctx, v)
	if err != nil || user == nil {
		return err
	}
	if err := r.keepVolume(ctx, v, true); err != nil {
		return err
	}
	r.emitVolumeKept(ctx, v, user)
	return nil
}

// serviceNeeding returns a service that needs v, or nil.
func (r *Reconciler) serviceNeeding(ctx context.Context, v *types.Volume) (*types.Service, error) {
	var services []types.Service
	if err := r.store.ListAll(ctx, types.ResourceTypeService, &services); err != nil {
		return nil, fmt.Errorf("list services to check who needs volume %s: %w", v.Name, err)
	}
	for i := range services {
		if services[i].NeedsVolume(v) {
			return &services[i], nil
		}
	}
	return nil, nil
}

func (r *Reconciler) emitVolumeKept(ctx context.Context, v *types.Volume, user *types.Service) {
	name := user.Namespace + "/" + user.Name
	r.logger.Info("Keeping a volume that another service needs",
		log.Str("volume", v.Namespace+"/"+v.Name), log.Str("needed_by", name))
	if r.events == nil {
		return
	}
	who := "service " + name
	if types.NS(user.Namespace) != types.NS(v.Namespace) {
		who = "a service in another namespace" // who reads this event may not see that service
	}
	if err := r.events.Emit(ctx, types.Event{
		Namespace: v.Namespace, Kind: "Volume", Name: v.Name, UID: v.ID, Level: types.EventLevelWarn, Reason: "VolumeKept",
		Message: fmt.Sprintf("kept, though service %s, which made it, was deleted: %s needs it. If nothing does any more, delete it with 'rune volume delete'", v.OwnerService, who),
	}); err != nil {
		r.logger.Warn("Failed to emit volume event", log.Str("volume", v.Name), log.Err(err))
	}
}

// keepVolume marks v as kept, and reads it again. needed is for a mark that
// nobody asked for (VolumeKept.Needed).
func (r *Reconciler) keepVolume(ctx context.Context, v *types.Volume, needed bool) error {
	var stored types.Volume
	err := r.store.UpdateFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		if needed && stored.Kept != nil || !stored.Keep(time.Now()) {
			return store.ErrSkipUpdate
		}
		stored.Kept.Leftover, stored.Kept.Needed = needed, needed
		return nil
	})
	if err != nil {
		return fmt.Errorf("keep volume %s: %w", v.Name, err)
	}
	*v = stored
	return nil
}

// deleteVolumeOf deletes v, unless it is kept on purpose or was detached from
// its service. Both can happen while the service is torn down.
func (r *Reconciler) deleteVolumeOf(ctx context.Context, v *types.Volume) (gone bool, err error) {
	var stored types.Volume
	err = r.store.DeleteFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		gone = stored.Kept == nil && stored.MadeBy(v.OwnerService)
		if !gone {
			return store.ErrSkipUpdate
		}
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return gone, err
}

// beginDeletingVolumes records on the service that its volumes are being
// deleted. It returns false if they must not be: a release rollback can lift
// the teardown up to this write, and relies on the volumes being there.
func (r *Reconciler) beginDeletingVolumes(ctx context.Context, service *types.Service) (bool, error) {
	var fresh types.Service
	ok := false
	err := r.store.UpdateFunc(ctx, types.ResourceTypeService, service.Namespace, service.Name, &fresh, func() error {
		md := fresh.Metadata
		ok = md != nil && md.DeletionTimestamp != nil && len(md.Finalizers) > 0 && md.Finalizers[0] == types.FinalizerTypeVolumeCleanup
		if !ok || md.DeletingVolumes {
			return store.ErrSkipUpdate
		}
		md.DeletingVolumes = true
		return nil
	}, store.WithOrchestrator())
	if err != nil {
		return false, fmt.Errorf("record that the volumes of %s/%s are being deleted: %w", service.Namespace, service.Name, err)
	}
	return ok, nil
}

// releaseVolumeBinding clears v's binding on the record as stored, only if
// it is still the binding v was listed with and the row is unchanged since.
// moved reports that the binding changed: the volume was bound since, by an
// instance whose use was never checked. touched reports the same binding
// rewritten, which a bind that shares the volume does.
func (r *Reconciler) releaseVolumeBinding(ctx context.Context, v *types.Volume) (released, moved, touched bool) {
	var stored types.Volume
	err := r.store.UpdateFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		released, moved, touched = false, false, false // UpdateFunc re-runs this on a conflict
		if stored.BoundNode != v.BoundNode || stored.BoundClaim != v.BoundClaim {
			moved = true
			return store.ErrSkipUpdate
		}
		if !stored.UpdatedAt.Equal(v.UpdatedAt) {
			touched = true
			return store.ErrSkipUpdate
		}
		if stored.BoundNode == "" && stored.BoundClaim == "" {
			return store.ErrSkipUpdate
		}
		stored.BoundNode = ""
		stored.BoundClaim = ""
		if stored.Handle != "" {
			stored.Status = types.VolumeStatusAvailable
		}
		released = true
		return nil
	})
	if err != nil {
		r.logger.Warn("Failed to release volume bind state during teardown",
			log.Str("volume", v.Name), log.Err(err))
		return false, false, false
	}
	return released, moved, touched
}

// setTeardownWait records on the tombstoned service why its teardown is
// waiting, or clears a reason it set earlier when msg is empty.
func (r *Reconciler) setTeardownWait(ctx context.Context, service *types.Service, msg string) {
	reason := ""
	if msg != "" {
		reason = types.ServiceReasonVolumeInUse
	}
	var fresh types.Service
	err := r.store.UpdateFunc(ctx, types.ResourceTypeService, service.Namespace, service.Name, &fresh, func() error {
		if reason == "" && fresh.StatusReason != types.ServiceReasonVolumeInUse {
			return store.ErrSkipUpdate
		}
		if fresh.StatusReason == reason && fresh.StatusMessage == msg {
			return store.ErrSkipUpdate
		}
		fresh.StatusReason = reason
		fresh.StatusMessage = msg
		return nil
	}, store.WithOrchestrator())
	if err != nil {
		r.logger.Debug("Failed to record teardown wait on service", log.Err(err))
	}
}

// --- GetDeletionStatus compatibility shim ---------------------------------
//
// The CLI/dashboard poll a DeletionOperation record via GetDeletionStatus.
// reconcileDeletion advances that record as teardown progresses. It is a shim,
// not the source of truth (the tombstoned service is), so all writes are
// best-effort — a failed shim write never blocks the teardown.

// findDeletionOp returns the non-terminal deletion-operation shim for a service.
func (r *Reconciler) findDeletionOp(ctx context.Context, service *types.Service) (*types.DeletionOperation, bool) {
	var ops []types.DeletionOperation
	if err := r.store.List(ctx, types.ResourceTypeDeletionOperation, service.Namespace, &ops); err != nil {
		return nil, false
	}
	for i := range ops {
		if ops[i].ServiceName == service.Name && ops[i].Status != types.DeletionOperationStatusCompleted {
			return &ops[i], true
		}
	}
	return nil, false
}

func (r *Reconciler) setDeletionOpStatus(ctx context.Context, service *types.Service, status types.DeletionOperationStatus) {
	op, ok := r.findDeletionOp(ctx, service)
	if !ok || op.Status == status {
		return
	}
	op.Status = status
	if err := r.store.Update(ctx, types.ResourceTypeDeletionOperation, op.Namespace, op.ID, op); err != nil {
		r.logger.Debug("Failed to update deletion-op shim status", log.Err(err))
	}
}

func (r *Reconciler) markDeletionOpCompleted(ctx context.Context, service *types.Service) {
	op, ok := r.findDeletionOp(ctx, service)
	if !ok {
		return
	}
	op.Status = types.DeletionOperationStatusCompleted
	op.DeletedInstances = op.TotalInstances
	now := time.Now()
	op.EndTime = &now
	if err := r.store.Update(ctx, types.ResourceTypeDeletionOperation, op.Namespace, op.ID, op); err != nil {
		r.logger.Debug("Failed to mark deletion-op shim completed", log.Err(err))
	}
}

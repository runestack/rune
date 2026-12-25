package reconciler

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Clients poll a DeletionOperation record to follow a delete. The service being
// deleted is what drives the teardown, so a failed progress update never blocks
// one. Who asked for the delete has to be recorded, though: a rollback reads it
// here once the service is gone.

// UnfinishedDeletionOps returns the operations following this service's
// deletion. Deletes that race each record one.
func (r *Reconciler) UnfinishedDeletionOps(ctx context.Context, service *types.Service) ([]types.DeletionOperation, error) {
	var ops []types.DeletionOperation
	if err := r.store.List(ctx, types.ResourceTypeDeletionOperation, service.Namespace, &ops); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list deletion operations: %w", err)
	}
	var mine []types.DeletionOperation
	for _, op := range ops {
		if op.ServiceName == service.Name && !op.Status.Finished() && (op.ServiceID == "" || op.ServiceID == service.ID) {
			mine = append(mine, op)
		}
	}
	return mine, nil
}

// updateDeletionOps applies change to every unfinished operation of service.
func (r *Reconciler) updateDeletionOps(ctx context.Context, service *types.Service, change func(*types.DeletionOperation)) error {
	ops, err := r.UnfinishedDeletionOps(ctx, service)
	if err != nil {
		return err
	}
	var errs []error
	for i := range ops {
		errs = append(errs, r.updateDeletionOp(ctx, &ops[i], change))
	}
	return errors.Join(errs...)
}

// updateDeletionOp leaves an operation that finished in the meantime alone. It
// writes only a real change: a teardown that is stuck comes through here on
// every retry, and the store keeps every version.
func (r *Reconciler) updateDeletionOp(ctx context.Context, op *types.DeletionOperation, change func(*types.DeletionOperation)) error {
	var fresh types.DeletionOperation
	return r.store.UpdateFunc(ctx, types.ResourceTypeDeletionOperation, op.Namespace, op.ID, &fresh, func() error {
		if fresh.Status.Finished() {
			return store.ErrSkipUpdate
		}
		before := fresh
		change(&fresh)
		if reflect.DeepEqual(before, fresh) {
			return store.ErrSkipUpdate
		}
		return nil
	})
}

// recordRequested marks the service's operations as asked for by someone
// besides a cast. With none to mark, as when storing the cast's own failed,
// it creates one: once the record is gone nothing else tells a rollback.
func (r *Reconciler) recordRequested(ctx context.Context, service *types.Service) error {
	ops, err := r.UnfinishedDeletionOps(ctx, service)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		now := time.Now()
		op := &types.DeletionOperation{
			ID:          fmt.Sprintf("delete-%s-%s-%d", service.Namespace, service.Name, now.UnixNano()),
			Namespace:   service.Namespace,
			ServiceName: service.Name,
			ServiceID:   service.ID,
			StartTime:   now,
			Status:      types.DeletionOperationStatusRunningFinalizers,
			Requested:   true,
		}
		return r.store.Create(ctx, types.ResourceTypeDeletionOperation, op.Namespace, op.ID, op)
	}
	var errs []error
	for i := range ops {
		errs = append(errs, r.updateDeletionOp(ctx, &ops[i], func(op *types.DeletionOperation) {
			op.Requested = true
			// An older server's has none, and a rollback matches on it.
			if op.ServiceID == "" {
				op.ServiceID = service.ID
			}
		}))
	}
	return errors.Join(errs...)
}

func (r *Reconciler) setDeletionOpStatus(ctx context.Context, service *types.Service, status types.DeletionOperationStatus) {
	if err := r.updateDeletionOps(ctx, service, func(op *types.DeletionOperation) { op.Status = status }); err != nil {
		r.logger.Debug("Failed to update deletion operations", log.Err(err))
	}
}

// SettleDeletionOps ends the operations for a name whose teardown is over, by
// what became of the service each was for. Call it whenever a teardown ends,
// and after recording an operation, since the teardown may have ended first.
func (r *Reconciler) SettleDeletionOps(ctx context.Context, namespace, name string) {
	var ops []types.DeletionOperation
	if err := r.store.List(ctx, types.ResourceTypeDeletionOperation, namespace, &ops); err != nil {
		r.logger.Debug("Failed to list deletion operations", log.Err(err))
		return
	}
	for i := range ops {
		if ops[i].ServiceName == name {
			r.settleDeletionOp(ctx, &ops[i])
		}
	}
}

// settleAllDeletionOps ends the operations left open by a server that stopped
// between removing a service and recording it.
func (r *Reconciler) settleAllDeletionOps(ctx context.Context) {
	var ops []types.DeletionOperation
	if err := r.store.ListAll(ctx, types.ResourceTypeDeletionOperation, &ops); err != nil {
		r.logger.Warn("Failed to list deletion operations", log.Err(err))
		return
	}
	for i := range ops {
		r.settleDeletionOp(ctx, &ops[i])
	}
}

func (r *Reconciler) settleDeletionOp(ctx context.Context, op *types.DeletionOperation) {
	if op.Status.Finished() {
		return
	}
	var service types.Service
	err := r.store.Get(ctx, types.ResourceTypeService, op.Namespace, op.ServiceName, &service)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		r.logger.Debug("Failed to read the service of a deletion operation", log.Err(err))
		return
	}

	var end func(*types.DeletionOperation)
	switch {
	case err != nil || replacedSince(op, &service):
		end = func(op *types.DeletionOperation) {
			op.Status = types.DeletionOperationStatusCompleted
			op.DeletedInstances = op.TotalInstances
		}
	case service.Metadata == nil || service.Metadata.DeletionTimestamp == nil:
		end = func(op *types.DeletionOperation) {
			op.Status = types.DeletionOperationStatusFailed
			op.FailureReason = "a release rollback restored the service"
		}
	default:
		return // still being deleted
	}
	if err := r.updateDeletionOp(ctx, op, func(op *types.DeletionOperation) {
		now := time.Now()
		op.EndTime = &now
		end(op)
	}); err != nil {
		r.logger.Debug("Failed to end a deletion operation", log.Str("operation", op.ID), log.Err(err))
	}
}

// replacedSince reports whether service is a later one than the operation was
// for.
func replacedSince(op *types.DeletionOperation, service *types.Service) bool {
	if op.ServiceID != "" {
		return service.ID != op.ServiceID
	}
	return service.Metadata != nil && service.Metadata.CreatedAt.After(op.StartTime)
}

package scaling

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Finished operations are kept for a waiting `rune scale` or `rune stop`,
// which reads its request's operation and the ones that superseded it to say
// why it ended, and for recovery, which resumes an operation only if it is
// its service's newest. The newest finished ones of each service and those
// that ended within the hour are enough for both.
const (
	keepFinishedPerService = 10
	keepFinishedFor        = time.Hour
	pruneBatch             = 100
)

var (
	pruneEvery      = time.Hour
	pruneBatchPause = 100 * time.Millisecond
)

// pruneLoop deletes old finished operations now and then every pruneEvery,
// until ctx ends. It takes no service's lock: it deletes only finished
// operations, each only if unchanged since it was read, and nothing writes a
// finished operation again, as every write first reads it in progress.
func (c *scalingController) pruneLoop(ctx context.Context) {
	ticker := time.NewTicker(pruneEvery)
	defer ticker.Stop()
	for {
		c.prune(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *scalingController) prune(ctx context.Context) {
	var ops []types.ScalingOperation
	var services []types.Service
	if err := c.store.ListAll(ctx, types.ResourceTypeScalingOperation, &ops); err != nil {
		c.logger.Warn("Cannot list scaling operations to prune", log.Err(err))
		return
	}
	if err := c.store.ListAll(ctx, types.ResourceTypeService, &services); err != nil {
		c.logger.Warn("Cannot list services to prune scaling operations", log.Err(err))
		return
	}
	old := prunable(ops, services, time.Now())
	deleted := 0
	for i, op := range old {
		if i > 0 && i%pruneBatch == 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(pruneBatchPause):
			}
		}
		gone, err := c.deleteIfUnchanged(store.RefuseWhenFull(ctx), op)
		if errors.Is(err, store.ErrDiskSpace) || ctx.Err() != nil {
			return // the next sweep tries again
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			c.logger.Warn("Cannot delete a finished scaling operation",
				log.Str("operation_id", op.ID), log.Err(err))
			continue
		}
		if gone {
			deleted++
		}
	}
	if deleted > 0 {
		c.logger.Info("Deleted old scaling operations", log.Int("count", deleted))
	}
}

// deleteIfUnchanged deletes op only if it is stored as it was read, and says
// whether it did.
func (c *scalingController) deleteIfUnchanged(ctx context.Context, op *types.ScalingOperation) (bool, error) {
	var stored types.ScalingOperation
	unchanged := false
	err := c.store.DeleteFunc(ctx, types.ResourceTypeScalingOperation, op.Namespace, op.ID, &stored, func() error {
		unchanged = stored.Status == op.Status && stored.EndTime.Equal(op.EndTime) && stored.StartTime.Equal(op.StartTime)
		if !unchanged {
			return store.ErrSkipUpdate
		}
		return nil
	})
	return err == nil && unchanged, err
}

// prunable picks the finished operations that ended over keepFinishedFor
// before now, leaving each service's newest keepFinishedPerService, ranked
// as recovery ranks them. Operations of a service that is gone, or of an
// earlier one with the name, rank for nothing.
func prunable(ops []types.ScalingOperation, services []types.Service, now time.Time) []*types.ScalingOperation {
	current := make(map[string]*types.Service, len(services))
	for i := range services {
		current[services[i].Namespace+"/"+services[i].Name] = &services[i]
	}
	ranked := map[string][]*types.ScalingOperation{}
	var others []*types.ScalingOperation
	for i := range ops {
		op := &ops[i]
		if op.Status == types.ScalingOperationStatusInProgress {
			continue
		}
		key := op.Namespace + "/" + op.ServiceName
		// Operations stored before the service's ID was recorded have none.
		if svc := current[key]; svc != nil && (op.ServiceID == "" || op.ServiceID == svc.ID) {
			ranked[key] = append(ranked[key], op)
		} else {
			others = append(others, op)
		}
	}
	for _, finished := range ranked {
		slices.SortFunc(finished, func(a, b *types.ScalingOperation) int {
			if newer(a, b) {
				return -1
			}
			return 1
		})
		if len(finished) > keepFinishedPerService {
			others = append(others, finished[keepFinishedPerService:]...)
		}
	}
	var old []*types.ScalingOperation
	for _, op := range others {
		if now.Sub(endedAt(op)) > keepFinishedFor {
			old = append(old, op)
		}
	}
	return old
}

func endedAt(op *types.ScalingOperation) time.Time {
	if op.EndTime.IsZero() {
		return op.StartTime
	}
	return op.EndTime
}

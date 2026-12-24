package instance

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
)

// restartMemory is how long a restarted instance waits for its replacement
// before that counts as a new one. It must not be longer than deleted instances
// are kept: when the replacement's own record is gone, the old one would seem
// to wait again. The restart backoff starts over after as long.
const restartMemory = 10 * time.Minute

// Restarted returns those of a service's instances that were stopped for a
// restart and have no replacement yet, the first one stopped first. The
// replacement takes over the name, so any newer instance with it is one.
func Restarted(instances []types.Instance, now time.Time) []types.Instance {
	newest := map[string]types.Instance{}
	for _, inst := range instances {
		if n, ok := newest[inst.Name]; !ok || inst.CreatedAt.After(n.CreatedAt) {
			newest[inst.Name] = inst
		}
	}
	var waiting []types.Instance
	for _, inst := range newest {
		if since, ok := stoppedForRestart(&inst, now); ok && now.Sub(since) < restartMemory {
			waiting = append(waiting, inst)
		}
	}
	slices.SortFunc(waiting, func(a, b types.Instance) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.Name, b.Name))
	})
	return waiting
}

// stoppedForRestart says when, or now if it is still being stopped.
func stoppedForRestart(inst *types.Instance, now time.Time) (time.Time, bool) {
	switch RestartReason(inst.FailureReason) {
	case RestartReasonManual, RestartReasonHealthCheckFailure, RestartReasonUpdate, RestartReasonFailure:
	default:
		return time.Time{}, false
	}
	switch {
	case inst.Status == types.InstanceStatusTerminating:
		return now, true
	case inst.FailedAt != nil: // it may have been deleted since, long after
		return *inst.FailedAt, true
	case inst.Status == types.InstanceStatusDeleted && inst.Metadata != nil && inst.Metadata.DeletionTimestamp != nil:
		return *inst.Metadata.DeletionTimestamp, true
	}
	return time.Time{}, false
}

// restartsOf is the restart count of a new instance with that name: one more
// than the instance had that it replaces, if that was stopped for a restart.
// The health controller's backoff continues from it.
func (c *Controller) restartsOf(ctx context.Context, service *types.Service, name string) int {
	var all []types.Instance
	if err := c.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &all); err != nil {
		c.logger.Warn("Failed to look up earlier restarts",
			log.Str("instance", name), log.Err(err))
		return 0
	}
	all = slices.DeleteFunc(all, func(inst types.Instance) bool {
		return inst.ServiceID != service.ID || inst.Name != name
	})
	waiting := Restarted(all, time.Now())
	switch {
	case len(waiting) == 0:
		return 0
	case waiting[0].Metadata == nil:
		return 1
	}
	return waiting[0].Metadata.RestartCount + 1
}

package instance

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// restartMemory is how long a restarted instance waits for its replacement
// before that counts as a new one. It must not be longer than deleted instances
// are kept: when the replacement's own record is gone, the old one would seem
// to wait again. It must also be longer than restartPauseMax.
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

// restartsOf is the restart count and streak of a new instance with that name,
// carried on from the instance it replaces if that one ended by a failure of
// the current version. A new version, or `rune restart`, starts both at 0.
func (c *Controller) restartsOf(ctx context.Context, service *types.Service, name string) (count, streak int) {
	var all []types.Instance
	if err := c.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &all); err != nil {
		c.logger.Warn("Failed to look up earlier restarts",
			log.Str("instance", name), log.Err(err))
		return 0, 0
	}
	all = slices.DeleteFunc(all, func(inst types.Instance) bool {
		return inst.ServiceID != service.ID || inst.Name != name
	})
	now := time.Now()
	waiting := Restarted(all, now)
	if len(waiting) == 0 || !failedThisVersion(service, &waiting[0]) {
		return 0, 0
	}
	prior := 0
	if waiting[0].Metadata != nil {
		prior = waiting[0].Metadata.RestartCount
	}
	ended, _ := stoppedForRestart(&waiting[0], now)
	return prior + 1, failureStreak(&waiting[0], ended)
}

// Restarts after a failure pause for restartPauseBase, doubling with each one
// in a row up to restartPauseMax; the first one doesn't wait. A slot that ran
// for restartForgiveAfter before it failed starts over. The same for crashes
// and failed health checks, so a slot failing both ways has one schedule.
const (
	restartPauseBase    = 10 * time.Second
	restartPauseMax     = 5 * time.Minute
	restartForgiveAfter = 10 * time.Minute
)

// failedThisVersion is for an instance that ended by a failure, under the
// service's current version. Only those make the next one wait.
func failedThisVersion(service *types.Service, inst *types.Instance) bool {
	switch RestartReason(inst.FailureReason) {
	case RestartReasonHealthCheckFailure, RestartReasonFailure:
	default:
		return false
	}
	return service.Metadata == nil || inst.Metadata == nil ||
		inst.Metadata.ServiceGeneration >= service.Metadata.TemplateGeneration
}

// failureStreak is how many restarts in a row an instance's failure makes,
// counting this one.
func failureStreak(inst *types.Instance, ended time.Time) int {
	if inst.Metadata == nil || ended.Sub(inst.CreatedAt) >= restartForgiveAfter {
		return 1
	}
	return inst.Metadata.RestartStreak + 1
}

// restartPause is the pause before the nth restart in a row.
func restartPause(n int) time.Duration {
	if n <= 1 {
		return 0
	}
	if n > 7 { // past the maximum; and no overflow
		return restartPauseMax
	}
	return min(restartPauseBase<<(n-2), restartPauseMax)
}

// RestartAt is when the replacement of an instance stopped for a restart may
// start. Zero if it needn't wait.
// One still being stopped counts as ending now: the health controller drains
// it first, and a replacement started meanwhile wouldn't wait at all.
func RestartAt(service *types.Service, inst *types.Instance) time.Time {
	now := time.Now()
	ended, ok := stoppedForRestart(inst, now)
	if !ok || !failedThisVersion(service, inst) {
		return time.Time{}
	}
	pause := restartPause(failureStreak(inst, ended))
	if pause == 0 {
		return time.Time{}
	}
	return ended.Add(pause)
}

// PullBack moves the times of a record kept after a failure, or deleted after a
// restart, that lie after now to now, and says if it did. They do after the
// clock was set back: the record would hold its slot until then, and stay
// newer than its replacements.
func PullBack(inst *types.Instance, now time.Time) bool {
	times := []*time.Time{&inst.CreatedAt, &inst.UpdatedAt}
	switch {
	case inst.FailedAt != nil:
		times = append(times, inst.FailedAt)
	case inst.Status == types.InstanceStatusDeleted && inst.Metadata != nil && inst.Metadata.DeletionTimestamp != nil:
		times = append(times, inst.Metadata.DeletionTimestamp) // stopped for a restart, then deleted
	default:
		return false
	}
	moved := false
	for _, at := range times {
		if at.After(now) {
			*at, moved = now, true
		}
	}
	return moved
}

// ForgetPauses lets a stopped service start at once when it is scaled up again:
// whoever does that means it to, as after `rune restart`. A scale or a cast of
// a service at 0 calls it before writing, so the pass that the write starts
// finds no pause; a pass that sees the service at 0 calls it too.
func ForgetPauses(ctx context.Context, st store.Store, service *types.Service, logger log.Logger) {
	var all []types.Instance
	if err := st.List(ctx, types.ResourceTypeInstance, service.Namespace, &all); err != nil {
		return
	}
	all = slices.DeleteFunc(all, func(inst types.Instance) bool { return inst.ServiceID != service.ID })
	for _, inst := range Restarted(all, time.Now()) {
		if RestartAt(service, &inst).IsZero() {
			continue
		}
		var fresh types.Instance
		err := st.UpdateFunc(ctx, types.ResourceTypeInstance, inst.Namespace, inst.ID, &fresh, func() error {
			if !ForgetStreak(&fresh) {
				return store.ErrSkipUpdate
			}
			return nil
		})
		if err != nil {
			logger.Warn("Failed to forget the pause of a stopped service",
				log.Str("instance", inst.ID), log.Err(err))
		}
	}
}

// ForgetStreak makes the replacement of a kept instance start at once, and
// reports whether it changed it.
func ForgetStreak(inst *types.Instance) bool {
	if inst.Metadata == nil || inst.Metadata.RestartStreak == 0 {
		return false
	}
	inst.Metadata.RestartStreak = 0
	if inst.StatusReason == types.ServiceReasonRestartBackoff {
		inst.StatusReason = ""
		inst.StatusMessage = "Not replaced: the service was stopped"
	}
	inst.UpdatedAt = time.Now()
	return true
}

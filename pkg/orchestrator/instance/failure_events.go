package instance

import (
	"context"
	"fmt"
	"time"

	"github.com/containerd/errdefs"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/types"
)

// Reasons of the events that say why an instance was replaced. Clients match
// on them.
const (
	eventInstanceCrashed   = "InstanceCrashed"
	eventInstanceLost      = "InstanceLost"
	eventHealthCheckFailed = "HealthCheckFailed"
)

const exitCodeTimeout = 3 * time.Second

// RecordFailure records why an instance that the caller is about to replace
// isn't running any more. It records nothing if the runner can't tell, or if
// the instance was already being torn down: whatever ended it was no crash
// then, and the first event about it has the reason.
func (c *Controller) RecordFailure(ctx context.Context, instance *types.Instance) {
	if c.teardowns.active(instance.ID) {
		return
	}
	// The caller's copy can be older than a restart that stopped the container.
	current, err := c.store.GetInstanceByID(ctx, instance.Namespace, instance.ID)
	if err != nil {
		return
	}
	switch current.Status {
	case types.InstanceStatusTerminating, types.InstanceStatusStopped, types.InstanceStatusFailed,
		types.InstanceStatusExited, types.InstanceStatusStalled, types.InstanceStatusDeleted:
		return
	}
	c.recordExit(ctx, current)
}

// recordExit reports false if the instance hasn't ended, as far as the runner
// can tell.
func (c *Controller) recordExit(ctx context.Context, instance *types.Instance) bool {
	// Without a container of its own, the runner can find that of an init step.
	if instance.ContainerEverCreatedAt == nil {
		return false
	}
	r, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return false
	}
	reporter, ok := r.(runner.ExitReporter)
	if !ok {
		return false
	}
	what := "container"
	if instance.Runner == types.RunnerTypeProcess {
		what = "process"
	}
	// A failing instance keeps its traffic until this returns.
	ctx, cancel := context.WithTimeout(ctx, exitCodeTimeout)
	defer cancel()
	code, ended, err := reporter.ExitCode(ctx, instance)
	switch {
	case errdefs.IsNotFound(err):
		c.emit(types.EventLevelWarn, instance, eventInstanceLost, fmt.Sprintf("its %s no longer exists", what))
	case err != nil:
		c.logger.Debug("Cannot tell how an instance ended",
			log.Str("instance", instance.ID), log.Err(err))
		return false
	case !ended:
		return false
	case code < 0:
		c.emit(types.EventLevelError, instance, eventInstanceCrashed, fmt.Sprintf("its %s exited", what))
	default:
		exitCode := int32(code) //nolint:gosec // the OS gives 8 bits, or 32 on Windows
		c.emitEvent(types.Event{Level: types.EventLevelError, Reason: eventInstanceCrashed,
			Message: fmt.Sprintf("its %s exited with code %d", what, code), ExitCode: &exitCode}, instance)
	}
	return true
}

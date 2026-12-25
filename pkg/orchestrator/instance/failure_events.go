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
	// For containers that ended while runed was down, as all do in a reboot;
	// a crash in that time looks the same. Docker restarting while runed
	// runs is not told apart from a crash.
	eventStoppedWhileDown = "InstanceStoppedWhileDown"
)

const exitCodeTimeout = 3 * time.Second

// RecordFailure records why an instance that the caller is about to replace
// isn't running any more. It records nothing if the runner can't tell, or if
// the instance was already being torn down: whatever ended it was no crash
// then, and the first event about it has the reason. It tells whether the
// instance crashed: ended by itself with an exit code while runed ran.
func (c *Controller) RecordFailure(ctx context.Context, instance *types.Instance) (crashed bool) {
	if c.teardowns.active(instance.ID) {
		return false
	}
	// The caller's copy can be older than a restart that stopped the container.
	current, err := c.store.GetInstanceByID(ctx, instance.Namespace, instance.ID)
	if err != nil {
		return false
	}
	switch current.Status {
	case types.InstanceStatusTerminating, types.InstanceStatusStopped, types.InstanceStatusFailed,
		types.InstanceStatusExited, types.InstanceStatusStalled, types.InstanceStatusDeleted:
		return false
	}
	_, crashed = c.recordExit(ctx, current)
	return crashed
}

// recordExit reports whether the instance has ended, as far as the runner can
// tell, and whether that was a crash.
func (c *Controller) recordExit(ctx context.Context, instance *types.Instance) (ended, crashed bool) {
	// Without a container of its own, the runner can find that of an init step.
	if instance.ContainerEverCreatedAt == nil {
		return false, false
	}
	r, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return false, false
	}
	reporter, ok := r.(runner.ExitReporter)
	if !ok {
		return false, false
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
		return false, false
	case !ended:
		return false, false
	default:
		return true, c.emitEnded(instance, what, code)
	}
	return true, false
}

// howItEnded says how a kept instance's container ended, as its crash event
// does, or "" if the runner can't tell.
func (c *Controller) howItEnded(ctx context.Context, instance *types.Instance, reason RestartReason) string {
	switch reason {
	case RestartReasonHealthCheckFailure:
		return "its health check failed"
	case RestartReasonFailure:
	default:
		return "" // only failures pause the replacement
	}
	r, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return ""
	}
	reporter, ok := r.(runner.ExitReporter)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, exitCodeTimeout)
	defer cancel()
	code, ended, err := reporter.ExitCode(ctx, instance)
	if err != nil || !ended {
		return ""
	}
	return exitMessage(instance, code)
}

func exitMessage(instance *types.Instance, code int) string {
	what := "container"
	if instance.Runner == types.RunnerTypeProcess {
		what = "process"
	}
	if code < 0 {
		return fmt.Sprintf("its %s exited", what)
	}
	return fmt.Sprintf("its %s exited with code %d", what, code)
}

func (c *Controller) emitEnded(instance *types.Instance, what string, code int) (crashed bool) {
	ev := types.Event{Level: types.EventLevelError, Reason: eventInstanceCrashed,
		Message: fmt.Sprintf("its %s exited", what)}
	if StoppedWhileDown(instance) {
		ev.Level, ev.Reason = types.EventLevelWarn, eventStoppedWhileDown
		ev.Message = fmt.Sprintf("its %s stopped while runed was not running", what)
	}
	if code >= 0 {
		exitCode := int32(code) //nolint:gosec // the OS gives 8 bits, or 32 on Windows
		ev.ExitCode = &exitCode
		if ev.Reason == eventInstanceCrashed {
			ev.Message += fmt.Sprintf(" with code %d", code)
		} else {
			ev.Message += fmt.Sprintf(" (exit code %d)", code)
		}
	}
	c.emitEvent(ev, instance)
	return ev.Reason == eventInstanceCrashed
}

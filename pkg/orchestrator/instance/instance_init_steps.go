// RUNE-121 init-step orchestration for the
// instance controller. Owns iteration order, runIf evaluation,
// per-step retry policy, and persistence of InitStepState. Runners
// only execute one step at a time via Runner.RunInit.

package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/types"
)

// initStepDefaultTimeout is used when a step does not declare its own.
var initStepDefaultTimeout = 5 * time.Minute

// initStepOnFailureMaxAttempts caps the controller-side retry loop for
// steps with restartPolicy=OnFailure. The first attempt counts.
var initStepOnFailureMaxAttempts = 3

// initStepOnFailureBackoff is the initial backoff between attempts.
// Exponential: 1s, 2s, 4s.
var initStepOnFailureBackoff = 1 * time.Second

// runInitSteps executes service.InitSteps against instance, in
// declaration order, before the main container is created. On any
// terminal failure it sets instance.Status=Failed (with a descriptive
// message) and returns a non-nil error so the caller bails out.
//
// Side effects:
//   - moves instance.Status to Initializing for the duration
//   - persists Instance.InitStates after every step transition
//   - never starts the main container; that is the caller's job
//
// runIf evaluation:
//   - always       → always run
//   - fileMissing  → stat the path against parent volume host paths;
//     run iff absent in every matching mount
//   - freshVolume  → run iff the step's volumes were empty before the first
//     step ran; see volumesFresh
func (c *Controller) runInitSteps(ctx context.Context, serviceRunner runner.Runner, service *types.Service, instance *types.Instance) error {
	if len(service.InitSteps) == 0 {
		return nil
	}

	serviceKey := initStepServiceKey(service)

	// Move to Initializing so watchers (cast --wait, get service) can
	// surface the new phase.
	instance.Status = types.InstanceStatusInitializing
	instance.StatusMessage = "Running init steps"
	if uerr := c.store.Update(ctx, types.ResourceTypeInstance, service.Namespace, instance.ID, instance); uerr != nil {
		c.logger.Error("Failed to mark instance Initializing",
			log.Str("instance", instance.ID),
			log.Err(uerr))
	}

	// Pre-allocate one row per declared step so observers see the full
	// plan immediately (Pending entries become Succeeded/Failed/Skipped
	// as we progress).
	instance.InitStates = make([]types.InitStepState, 0, len(service.InitSteps))
	for _, step := range service.InitSteps {
		instance.InitStates = append(instance.InitStates, types.InitStepState{
			Name:   step.Name,
			Status: types.InitStepStatusPending,
		})
	}
	c.persistInitStates(ctx, instance)

	fail := func(step, message string, err error) error {
		instance.Status = types.InstanceStatusFailed
		instance.StatusMessage = fmt.Sprintf("init step %q: %s", step, message)
		if uerr := c.store.Update(ctx, types.ResourceTypeInstance, service.Namespace, instance.ID, instance); uerr != nil {
			c.logger.Error("Failed to mark instance Failed after init step",
				log.Str("instance", instance.ID),
				log.Err(uerr))
		}
		return fmt.Errorf("init step %q failed: %w", step, err)
	}

	// Decided for every step before the first one runs, because a step's own
	// output must not make the volume look used to the next.
	skips := make([]string, len(service.InitSteps))
	for i, step := range service.InitSteps {
		if !onFreshVolume(step) {
			continue
		}
		skip, err := c.volumesFresh(ctx, instance, step, serviceKey)
		if err != nil {
			return fail(step.Name, err.Error(), err)
		}
		skips[i] = skip
	}
	for i, step := range service.InitSteps {
		if !onFreshVolume(step) || skips[i] != "" {
			continue
		}
		if err := c.recordInit(ctx, instance, step, serviceKey, false); err != nil {
			return fail(step.Name, err.Error(), err)
		}
	}

	for i := range service.InitSteps {
		step := service.InitSteps[i]
		state := &instance.InitStates[i]

		skipReason := skips[i]
		if !onFreshVolume(step) {
			_, skipReason = c.evaluateRunIf(step, instance)
		}
		if skipReason != "" {
			state.Status = types.InitStepStatusSkipped
			state.Message = skipReason
			c.persistInitStates(ctx, instance)
			c.logger.Info("Init step skipped",
				log.Str("instance", instance.ID),
				log.Str("step", step.Name),
				log.Str("reason", skipReason))
			continue
		}

		if err := c.executeInitStep(ctx, serviceRunner, instance, step, state); err != nil {
			return fail(step.Name, state.Message, err)
		}
	}

	// The service may start only once this is recorded: until then, the steps
	// would run again on whatever it has written.
	for i, step := range service.InitSteps {
		if instance.InitStates[i].Status != types.InitStepStatusSucceeded {
			continue
		}
		if err := c.recordInit(ctx, instance, step, serviceKey, true); err != nil {
			return fail(step.Name, err.Error(), err)
		}
	}
	return nil
}

func onFreshVolume(step types.InitStep) bool {
	return step.RunIf.Type == "" || step.RunIf.Type == types.RunIfFreshVolume
}

// initStepServiceKey is the key a service has in Volume.InitializedFor and
// Volume.InitStartedFor.
func initStepServiceKey(svc *types.Service) string {
	return svc.Namespace + "/" + svc.ID
}

// recordInit records on every volume the step may use that initialization for
// serviceKey has started or, if done, that it has finished.
func (c *Controller) recordInit(ctx context.Context, instance *types.Instance, step types.InitStep, serviceKey string, done bool) error {
	now := time.Now().UTC()
	for _, m := range selectInitVolumes(instance, step, "") {
		if m.VolumeName == "" {
			continue // host-only mount, no Volume resource to anchor on
		}
		// Only these fields, on the record as stored, so a concurrent write
		// to the volume is not undone.
		var vol types.Volume
		ns := initVolumeNamespace(instance, m)
		if err := c.store.UpdateFunc(ctx, types.ResourceTypeVolume, ns, m.VolumeName, &vol, func() error {
			if !done {
				if vol.InitStartedFor == nil {
					vol.InitStartedFor = make(map[string]time.Time, 1)
				}
				vol.InitStartedFor[serviceKey] = now
				return nil
			}
			delete(vol.InitStartedFor, serviceKey)
			if vol.InitializedFor == nil {
				vol.InitializedFor = make(map[string]time.Time, 1)
			}
			vol.InitializedFor[serviceKey] = now
			return nil
		}); err != nil {
			return fmt.Errorf("record initialization on volume %s/%s: %w", ns, m.VolumeName, err)
		}
	}
	return nil
}

func initVolumeNamespace(instance *types.Instance, m types.ResolvedVolumeMount) string {
	if m.VolumeNamespace != "" {
		return m.VolumeNamespace
	}
	return instance.Namespace
}

// volumesFresh returns why a freshVolume step must be skipped, or "" if it
// should run.
//
// The record on the volume isn't enough to run it. A volume can hold data and
// have no record: retained from a deleted service, restored from a snapshot,
// or used by another service. The step may well erase it, so it runs only on
// empty volumes, or to finish what it started on one.
func (c *Controller) volumesFresh(ctx context.Context, instance *types.Instance, step types.InitStep, serviceKey string) (skip string, err error) {
	started, used := false, ""
	for _, m := range selectInitVolumes(instance, step, "") {
		if m.VolumeName == "" {
			continue // host-only mount, no Volume resource to consult
		}
		ns := initVolumeNamespace(instance, m)
		var vol types.Volume
		if err := c.store.Get(ctx, types.ResourceTypeVolume, ns, m.VolumeName, &vol); err != nil {
			return "", fmt.Errorf("read volume %s/%s: %w", ns, m.VolumeName, err)
		}
		if _, ok := vol.InitializedFor[serviceKey]; ok {
			return fmt.Sprintf("freshVolume: %s/%s already initialised for %s", ns, m.VolumeName, serviceKey), nil
		}
		if _, ok := vol.InitStartedFor[serviceKey]; ok {
			started = true
		}
		hasData, err := holdsData(m)
		if err != nil {
			return "", fmt.Errorf("check whether volume %s/%s is empty: %w", ns, m.VolumeName, err)
		}
		if hasData {
			used = ns + "/" + m.VolumeName
		}
	}
	if started || used == "" {
		return "", nil
	}
	skip = fmt.Sprintf("freshVolume: %s already holds data", used)
	c.emit(types.EventLevelWarn, instance, "InitStepSkipped", fmt.Sprintf(
		"Init step %q didn't run: volume %s already holds data, which the step could erase. To run it, empty the volume first", step.Name, used))
	return skip, nil
}

// holdsData reports whether the part of the volume that m mounts has anything
// in it. A new ext4 filesystem has lost+found, which doesn't count.
func holdsData(m types.ResolvedVolumeMount) (bool, error) {
	if m.Source == "" {
		return false, errors.New("it has no path on this node")
	}
	entries, err := os.ReadDir(filepath.Join(m.Source, m.SubPath))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if errors.Is(err, os.ErrPermission) {
		return true, nil // a database took it for itself
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Name() != "lost+found" {
			return true, nil
		}
	}
	return false, nil
}

// executeInitStep runs a single step honouring its restart policy and
// timeout. It updates state in place and persists after each attempt.
// Returns nil on success; non-nil only when the step has exhausted its
// retries or hit a non-retryable failure (Never policy).
func (c *Controller) executeInitStep(
	ctx context.Context,
	r runner.Runner,
	instance *types.Instance,
	step types.InitStep,
	state *types.InitStepState,
) error {
	maxAttempts := 1
	if step.RestartPolicy == types.InitStepRestartOnFailure || step.RestartPolicy == "" {
		maxAttempts = initStepOnFailureMaxAttempts
	}

	timeout := initStepDefaultTimeout
	if step.Timeout > 0 {
		timeout = step.Timeout
	}

	backoff := initStepOnFailureBackoff
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			state.Status = types.InitStepStatusFailed
			state.Reason = types.InitStepReasonRuntimeError
			state.Message = "context cancelled"
			c.persistInitStates(ctx, instance)
			return ctx.Err()
		}

		state.Status = types.InitStepStatusRunning
		state.Attempts = attempt
		state.StartedAt = time.Now().UTC()
		state.FinishedAt = time.Time{}
		state.ExitCode = 0
		state.Reason = ""
		state.Message = ""
		c.persistInitStates(ctx, instance)

		stepCtx, cancel := context.WithTimeout(ctx, timeout)
		exit, err := r.RunInit(stepCtx, instance, step)
		cancel()

		state.FinishedAt = time.Now().UTC()
		state.ExitCode = exit

		if err == nil && exit == 0 {
			state.Status = types.InitStepStatusSucceeded
			c.persistInitStates(ctx, instance)
			c.logger.Info("Init step succeeded",
				log.Str("instance", instance.ID),
				log.Str("step", step.Name),
				log.Int("attempt", attempt))
			return nil
		}

		// Classify failure.
		switch {
		case errors.Is(err, runner.ErrInitNotSupported):
			state.Status = types.InitStepStatusFailed
			state.Reason = types.InitStepReasonRuntimeError
			state.Message = "runner does not support init steps (RUNE-121 S5)"
			c.persistInitStates(ctx, instance)
			return err // non-retryable
		case errors.Is(err, context.DeadlineExceeded):
			state.Reason = types.InitStepReasonTimeout
			state.Message = fmt.Sprintf("attempt %d timed out after %s", attempt, timeout)
			lastErr = err
		case err != nil:
			state.Reason = types.InitStepReasonRuntimeError
			state.Message = fmt.Sprintf("attempt %d: %v", attempt, err)
			lastErr = err
		default: // exit != 0
			state.Reason = types.InitStepReasonNonZeroExit
			state.Message = fmt.Sprintf("attempt %d exited with code %d", attempt, exit)
			lastErr = fmt.Errorf("non-zero exit code %d", exit)
		}

		if step.RestartPolicy == types.InitStepRestartNever {
			state.Status = types.InitStepStatusFailed
			c.persistInitStates(ctx, instance)
			return lastErr
		}

		if attempt < maxAttempts {
			c.logger.Warn("Init step failed; will retry",
				log.Str("instance", instance.ID),
				log.Str("step", step.Name),
				log.Int("attempt", attempt),
				log.Int("max_attempts", maxAttempts),
				log.Err(lastErr))
			// Persist the interim Failed-but-retrying state so observers
			// see attempts climb.
			state.Status = types.InitStepStatusFailed
			c.persistInitStates(ctx, instance)

			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			backoff *= 2
		}
	}

	state.Status = types.InitStepStatusFailed
	c.persistInitStates(ctx, instance)
	return lastErr
}

// persistInitStates writes the instance back to the store. Errors are
// logged but not propagated; loss of a single status update is recoverable
// and we don't want a transient store hiccup to nuke an in-flight init.
func (c *Controller) persistInitStates(ctx context.Context, instance *types.Instance) {
	if err := c.store.Update(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, instance); err != nil {
		c.logger.Warn("Failed to persist init step state",
			log.Str("instance", instance.ID),
			log.Err(err))
	}
}

// evaluateRunIf returns (run, skipReason) for a step that isn't freshVolume.
//
// fileMissing  — stat runIf.path, an absolute container path, against
//
//	every parent volume permitted by step.Volumes (or all parents if
//	the filter is nil). The path is translated through the mount:
//	<Source>/<SubPath>/<path relative to MountPath>. Mounts that do
//	not contain the path are skipped; validation rejects a path that
//	is outside every mount. Run iff the file is absent in every
//	matching mount. A nil/empty step.RunIf.Volume considers all
//	permitted mounts; a non-empty one restricts to that single name.
//
// always       — always run.
func (c *Controller) evaluateRunIf(step types.InitStep, instance *types.Instance) (bool, string) {
	switch step.RunIf.Type {
	case types.RunIfAlways:
		return true, ""

	case types.RunIfFileMissing:
		mounts := selectInitVolumes(instance, step, step.RunIf.Volume)
		if len(mounts) == 0 {
			// No matching mount on the instance — nothing to check, so
			// the file is trivially missing. Run.
			return true, ""
		}
		for _, m := range mounts {
			if m.Source == "" || m.MountPath == "" {
				continue
			}
			rel, err := filepath.Rel(filepath.Clean(m.MountPath), filepath.Clean(step.RunIf.Path))
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			full := filepath.Join(m.Source, m.SubPath, rel)
			if _, err := os.Stat(full); err == nil {
				return false, fmt.Sprintf("fileMissing: %s exists in volume %q", step.RunIf.Path, m.Name)
			}
		}
		return true, ""

	default:
		// Validation should reject this; treat unknown as "run" to fail
		// loudly in the runner rather than silently skip.
		return true, ""
	}
}

// selectInitVolumes returns the subset of instance volume mounts that
// match the step's `volumes` filter (nil = all, [] = none, [...] =
// named) further narrowed by an optional single-volume name (used by
// runIf.fileMissing.volume).
func selectInitVolumes(instance *types.Instance, step types.InitStep, volumeFilter string) []types.ResolvedVolumeMount {
	if instance.Metadata == nil {
		return nil
	}
	allow := func(name string) bool {
		if step.Volumes == nil {
			return true
		}
		for _, v := range step.Volumes {
			if v == name {
				return true
			}
		}
		return false
	}
	out := make([]types.ResolvedVolumeMount, 0, len(instance.Metadata.VolumeMounts))
	for _, vm := range instance.Metadata.VolumeMounts {
		if !allow(vm.Name) {
			continue
		}
		if volumeFilter != "" && vm.Name != volumeFilter {
			continue
		}
		out = append(out, vm)
	}
	return out
}

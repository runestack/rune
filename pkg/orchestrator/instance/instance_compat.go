// Instance-vs-service compatibility classification (drives the update
// plan). Split from instance_controller.go (RUNE-311); restructured in Phase 2 as
// pre-checks → observe → pure classify (RUNE-311 D5).

package instance

import (
	"context"
	"errors"
	"fmt"

	"github.com/containerd/errdefs"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// CompatClass is the outcome of comparing an instance against its service's
// current spec. The distinction is the heart of RUNE-042: the old single
// boolean conflated two categories with opposite urgency, so a template
// change and a crashed container took the same code path — delete everything,
// recreate everything. A rate limit on that boolean would also have throttled
// crash recovery, which is why the split has to come first.
type CompatClass int

const (
	// CompatOK — the instance matches the spec; leave it alone.
	CompatOK CompatClass = iota

	// CompatBroken — the instance is not serving anyone (crashed, terminal
	// in the runner, unreachable, or owned by a different service). Repair
	// immediately and unbudgeted: waiting cannot help, and no traffic is
	// lost by replacing it now.
	CompatBroken

	// CompatOutdated — the instance is serving fine, it is just running an
	// older template. Replacement is voluntary, so it is what the update
	// budget governs.
	CompatOutdated

	// CompatStale — the instance matches the spec and runs, but on node
	// settings it can only pick up by being recreated (see
	// runner.SettingsChecker). Nobody asked for that replacement, so leaving
	// the instance alone is always allowed.
	CompatStale

	// CompatUnknown — the runner could not say whether the instance runs, for
	// example because Docker is restarting. Replacing it could destroy a
	// healthy instance, so the only right thing to do is to ask again later.
	CompatUnknown

	// CompatStopping — its container has ended because runed is stopping it.
	// It serves nobody and is not broken: the teardown finishes it.
	CompatStopping

	// CompatGone — its container has ended, and its record has left the
	// service or changed since the caller read it: a teardown has finished
	// meanwhile. The pass leaves it out; the next one reads it again.
	CompatGone
)

// ErrUnknownState is why an instance of class CompatUnknown is not updated.
var ErrUnknownState = errors.New("can't tell whether the instance is running")

// CompatVerdict carries the class plus the human-facing reason that has
// always been logged and surfaced in events. A CompatOK with a reason is an
// instance that ought to be replaced, but could not be started again.
type CompatVerdict struct {
	Class  CompatClass
	Reason string
}

// Compatible reports whether the instance needs no action — the predicate the
// pre-RUNE-042 boolean expressed.
func (v CompatVerdict) Compatible() bool { return v.Class == CompatOK }

// instanceObservation is what observeInstance learned from the runner.
// brokenReason, when non-empty, means the runner doesn't have the instance —
// classified CompatBroken as-is. unknownReason, when non-empty, means the
// runner gave no answer.
//
// staleReason, when non-empty, means the instance runs but with settings the
// node has outgrown (see runner.SettingsChecker).
type instanceObservation struct {
	status        types.InstanceStatus
	brokenReason  string
	unknownReason string
	staleReason   string
	// ranToEnd is set for a stopped container that ran and exited with code
	// 0, as opposed to one that was created but never started, or is paused.
	ranToEnd bool
}

// preClassifyInstance is the store-only prefix of classification: the checks
// that return a verdict without ever touching the runner. It runs FIRST so
// records the runner must not be asked about — notably a Stalled
// stuck-in-create record deliberately held in place by the churn guard —
// are never probed, healed, or persisted per reconcile tick (RUNE-311 D5).
// done=false means no verdict yet: observe, then classify.
func preClassifyInstance(instance *types.Instance, service *types.Service) (v CompatVerdict, done bool) {
	// Belongs to a different service: not this service's instance at all.
	if instance.ServiceID != service.ID {
		return CompatVerdict{CompatBroken, "instance belongs to different service"}, true
	}

	// Stuck-in-create record: Status=Failed (or Stalled) but a
	// container was never successfully created for this UUID
	// (precondition failure such as StorageClassMissing, missing
	// secret, image-pull error). The slot is legitimately held by
	// this record — classifying it as anything but OK would trigger
	// tombstone+recreate-with-new-UUID every reconcile tick, the
	// exact churn that RUNE-BUG-RECONCILER-CHURN-ON-STABLE-PRECONDITION-FAILURE
	// describes. Report OK so the reconciler leaves the record in
	// place; the reconciler's retry-in-place branch handles backoff
	// (Failed) or holds-without-retry (Stalled — `rune restart <service>`
	// re-arms it, and so does a new version: the reconciler tries a record
	// left from an older one again at once, see WaitsForCurrentVersion).
	//
	// This guard stays FIRST and stays OK. Everything below assumes a
	// container existed at some point.
	if instance.ContainerEverCreatedAt == nil &&
		(instance.Status == types.InstanceStatusFailed || instance.Status == types.InstanceStatusStalled) {
		return CompatVerdict{CompatOK, ""}, true
	}

	// --- liveness first: is this instance serving anyone? ---

	// Recorded terminal state.
	if instance.Status == types.InstanceStatusFailed ||
		instance.Status == types.InstanceStatusExited ||
		instance.Status == types.InstanceStatusUnknown {
		return CompatVerdict{CompatBroken,
			fmt.Sprintf("instance is in failed state: %s", string(instance.Status))}, true
	}

	return CompatVerdict{}, false
}

// observeInstance asks the runner about the instance and owns the heal
// side effects that used to hide inside classification (RUNE-311 D5): the Docker
// runner self-heals a stale ContainerID inside Status (re-resolving via
// the rune.instance.id label and mutating the in-hand instance), and a
// detected heal is persisted UNCONDITIONALLY — never gated on the later
// verdict — so the health controller's next probe dials the LIVE
// container's IP. An unpersisted heal leaves probes timing out against
// the dead container's address, the restart-churn loop PR #155 broke.
func (c *Controller) observeInstance(ctx context.Context, instance *types.Instance) instanceObservation {
	r, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return instanceObservation{unknownReason: fmt.Sprintf("failed to get runner: %v", err)}
	}

	prevContainerID := instance.ContainerID
	status, err := r.Status(ctx, instance)
	if errdefs.IsNotFound(err) {
		return instanceObservation{brokenReason: fmt.Sprintf("instance not found in runner: %v", err)}
	}
	if err != nil {
		return instanceObservation{unknownReason: fmt.Sprintf("failed to get its status from the runner: %v", err)}
	}
	if instance.ContainerID != prevContainerID {
		c.persistHealedContainerMapping(ctx, instance)
	}
	obs := instanceObservation{status: status}
	if status == types.InstanceStatusStopped {
		obs.ranToEnd = ranToEnd(ctx, r, instance)
	}
	if checker, ok := r.(runner.SettingsChecker); ok && status == types.InstanceStatusRunning {
		stale, err := checker.StaleSettings(ctx, instance)
		if err != nil {
			// Unknown is not stale; the next reconcile asks again.
			c.logger.Debug("Could not check instance settings",
				log.Str("instance", instance.ID), log.Err(err))
		}
		obs.staleReason = stale
	}
	return obs
}

// ranToEnd tells whether a stopped container ended by itself after it ran. A
// runner that can't say is taken at its word.
func ranToEnd(ctx context.Context, r runner.Runner, instance *types.Instance) bool {
	reporter, ok := r.(runner.ExitReporter)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, exitCodeTimeout)
	defer cancel()
	_, ended, err := reporter.ExitCode(ctx, instance)
	return err == nil && ended
}

// stoppedBy tells whether a container the runner reports as ended was
// stopped by runed rather than by itself, and how the pass is to count it: a
// teardown either runs, or has left the record Stopped, kept, deleted or with
// another container.
// Asked after the runner, in this order: a teardown that ends in between has
// written the record by then, and the caller's copy of it can be older than
// both.
func (c *Controller) stoppedBy(ctx context.Context, instance *types.Instance) (CompatClass, bool) {
	if c.teardowns.active(instance.ID) {
		return CompatStopping, true
	}
	fresh, err := c.store.GetInstanceByID(ctx, instance.Namespace, instance.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return CompatGone, true
	case err != nil:
		return 0, false
	case fresh.Status == types.InstanceStatusTerminating:
		return CompatStopping, true
	case !fresh.CountsTowardScale() || fresh.ContainerID != instance.ContainerID ||
		(fresh.Status == types.InstanceStatusStopped && instance.Status != types.InstanceStatusStopped):
		return CompatGone, true
	}
	// Still the slot's, as after Starting turned to Running: it ended by itself.
	return 0, false
}

// classifyObserved is the pure remainder of classification: given the
// instance, the service spec, and what the runner reported, produce the
// verdict. No store, no runner, no side effects — table-testable.
//
// Check order matters and differs from the pre-RUNE-042 function in one
// deliberate way: the runner-liveness checks run BEFORE the template
// generation check. In the old order an instance that was dead in the runner
// but also on an old template reported "template changed" and would, once the
// budget exists, be treated as a serving instance awaiting a voluntary
// replacement — counted as available, retired under budget. Classification
// has to ask "is it alive?" before "is it current?".
func classifyObserved(instance *types.Instance, service *types.Service, obs instanceObservation, logger log.Logger) CompatVerdict {
	if obs.brokenReason != "" {
		return CompatVerdict{CompatBroken, obs.brokenReason}
	}
	if obs.unknownReason != "" {
		return CompatVerdict{CompatUnknown, obs.unknownReason}
	}

	// Alive in the store but ended in the runner, also with code 0: nothing
	// starts it again but its replacement.
	if obs.status == types.InstanceStatusExited || obs.status == types.InstanceStatusFailed || obs.ranToEnd {
		return CompatVerdict{CompatBroken, "instance is in terminal state in the runner"}
	}

	// --- then currency: is this instance running the current template? ---

	// Check the service TEMPLATE generation — not Generation, which also
	// advances on scale changes (RFC #129 Phase 2). Comparing Generation here
	// made every scale op recreate its surviving containers (issue #142); the
	// template counter only moves on a real template change, where
	// replacement is correct. Pre-migration state is safe by construction:
	// services from before that change have TemplateGeneration 0, which is
	// never "newer" than any recorded instance generation, so nothing bounces
	// until the next cast stamps it.
	if instance.Metadata != nil {
		if instanceGen := instance.Metadata.ServiceGeneration; instanceGen != 0 {
			if instanceGen < service.Metadata.TemplateGeneration {
				logger.Debug("Service template changed, instance is outdated",
					log.Str("instance", instance.ID),
					log.Int64("instance_generation", instanceGen),
					log.Int64("template_generation", service.Metadata.TemplateGeneration))
				return CompatVerdict{CompatOutdated,
					fmt.Sprintf("service template changed: %d -> %d", instanceGen, service.Metadata.TemplateGeneration)}
			}
		} else if service.Metadata.TemplateGeneration > 0 {
			// No recorded generation but the service's template has been
			// stamped: adopt the template by replacement.
			logger.Debug("Instance missing template generation, is outdated",
				log.Str("instance", instance.ID),
				log.Int64("template_generation", service.Metadata.TemplateGeneration))
			return CompatVerdict{CompatOutdated, "instance missing service template generation"}
		}
	}

	// For Docker-based instances, perform additional template checks. These
	// predate TemplateGeneration and are largely redundant with it now, but
	// they still catch drift on a service whose template counter has not been
	// stamped yet (pre-migration records).
	if instance.ContainerID != "" && service.Runtime == "docker" {
		if instance.Metadata != nil {
			if instance.Metadata.Image != "" {
				if instance.Metadata.Image != service.Image {
					return CompatVerdict{CompatOutdated,
						fmt.Sprintf("image changed: %s -> %s", instance.Metadata.Image, service.Image)}
				}
			} else {
				// If we can't determine the original image, be cautious and replace.
				logger.Debug("Cannot determine original image for instance, assuming outdated")
				return CompatVerdict{CompatOutdated, "cannot determine original image"}
			}
		}

		// Check for significant resource changes
		if service.Resources.CPU.Limit != "" || service.Resources.Memory.Limit != "" {
			if instance.Resources == nil ||
				(instance.Resources.CPU.Limit != service.Resources.CPU.Limit) ||
				(instance.Resources.Memory.Limit != service.Resources.Memory.Limit) {
				return CompatVerdict{CompatOutdated, "resource requirements changed"}
			}
		}

		// Check for significant environment changes. Note this is
		// one-directional — it only checks that every SERVICE env var is
		// present and equal on the instance, so a REMOVED var does not show
		// up here. TemplateGeneration does move on removal, so the case is
		// covered; this loop is the pre-migration fallback.
		if len(service.Env) > 0 {
			for key, value := range service.Env {
				// Skip RUNE internal environment variables
				if len(key) > 5 && key[:5] == "RUNE_" {
					continue
				}
				instanceValue, exists := instance.Environment[key]
				if !exists || instanceValue != value {
					return CompatVerdict{CompatOutdated,
						fmt.Sprintf("environment variable %s changed or missing", types.QuoteEnvName(key))}
				}
			}
		}
	}

	// For process-based instances, perform process-specific checks
	if instance.PID != 0 && service.Runtime == "process" {
		if instance.Process != nil && service.Process != nil {
			if instance.Process.Command != service.Process.Command ||
				!areStringSlicesEqual(instance.Process.Args, service.Process.Args) {
				return CompatVerdict{CompatOutdated, "process command or arguments changed"}
			}
			if instance.Process.WorkingDir != service.Process.WorkingDir {
				return CompatVerdict{CompatOutdated, "process working directory changed"}
			}
		}
	}

	// Last, so that a template change is rolled out as the update it is.
	if obs.staleReason != "" {
		return CompatVerdict{CompatStale, obs.staleReason}
	}

	return CompatVerdict{CompatOK, ""}
}

// ClassifyInstance compares an instance against its service's current spec:
// store-only pre-checks, then runner observation (with its heal persisted
// unconditionally), then the pure classifier. See preClassifyInstance,
// observeInstance, classifyObserved.
func (c *Controller) ClassifyInstance(ctx context.Context, instance *types.Instance, service *types.Service) CompatVerdict {
	if v, done := preClassifyInstance(instance, service); done {
		return v
	}
	obs := c.observeInstance(ctx, instance)
	v := classifyObserved(instance, service, obs, c.logger)
	if v.Class == CompatBroken && obs.status != "" {
		if class, stopped := c.stoppedBy(ctx, instance); stopped {
			return CompatVerdict{class, "its container was stopped by runed"}
		}
	}
	if v.Class == CompatStale {
		if err := c.canRecreate(ctx, service, instance); err != nil {
			return CompatVerdict{CompatOK, fmt.Sprintf("%s; a new one could not start: %v", v.Reason, err)}
		}
	}
	return v
}

// canRecreate returns what a replacement for a running instance would lack to
// start, nil for nothing. The instance already has it all, so its
// secret or config can have been deleted since, and its volumes may not be
// mounted as far as the agent knows: while runed starts, or while a cloud
// API rejects its token.
func (c *Controller) canRecreate(ctx context.Context, service *types.Service, instance *types.Instance) error {
	if service.RestartPolicy == types.RestartPolicyNever {
		return errors.New("its restart policy is Never")
	}
	if _, err := c.prepareEnvVars(ctx, service, instance); err != nil {
		return err
	}
	// Resolving a volume binds it, so leave those to volumesMounted.
	files := *service
	files.Volumes = nil
	if err := c.resolveMounts(ctx, &files, &types.Instance{Namespace: instance.Namespace}); err != nil {
		return err
	}
	if !c.mounts.volumesMounted(ctx, service, instance) {
		return errors.New("its volumes are not mounted, as is normal just after runed starts")
	}
	return nil
}

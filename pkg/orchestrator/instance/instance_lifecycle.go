// Instance lifecycle: create/retry/recreate/update/stop/delete/restart
// and runner-state collection. Split from instance_controller.go (RUNE-311).

package instance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// RunningInstance represents an instance found running in a runner
type RunningInstance struct {
	Instance   *types.Instance
	IsOrphaned bool
	Runner     types.RunnerType
}

func (c *Controller) GetInstanceByID(ctx context.Context, namespace, instanceID string) (*types.Instance, error) {
	return c.store.GetInstanceByID(ctx, namespace, instanceID)
}

func (c *Controller) ListInstances(ctx context.Context, namespace string) ([]*types.Instance, error) {
	var instances []*types.Instance
	err := c.store.List(ctx, types.ResourceTypeInstance, namespace, &instances)
	if err != nil {
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}

	return instances, nil
}

func (c *Controller) ListRunningInstances(ctx context.Context, namespace string) ([]*types.Instance, error) {
	runningInstances, _, err := c.CollectRunningInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list running instances: %w", err)
	}

	// get all instances from store
	var storeInstances []types.Instance
	err = c.store.List(ctx, types.ResourceTypeInstance, "", &storeInstances)
	if err != nil {
		return nil, fmt.Errorf("failed to list instances: %w", err)
	}

	// filter instances by running instances. An empty namespace means "all
	// namespaces" (matching the store.List semantics above) — the agent log
	// forwarder relies on this to tap running instances across every namespace.
	runningInstancesPointers := make([]*types.Instance, 0, len(runningInstances))
	for _, instance := range runningInstances {
		for i := range storeInstances {
			storeInstance := storeInstances[i]
			if instance.Instance.ID == storeInstance.ID && (namespace == "" || storeInstance.Namespace == namespace) {
				runningInstancesPointers = append(runningInstancesPointers, &storeInstance)
			}
		}
	}

	return runningInstancesPointers, nil
}

// CreateInstance creates a new instance for a service
// This would be simplified to only handle the pure creation case
func (c *Controller) CreateInstance(ctx context.Context, service *types.Service, instanceName string, ordinal int) (*types.Instance, error) {
	c.logger.Info("Creating new instance",
		log.Str("service", service.Name),
		log.Str("namespace", service.Namespace),
		log.Str("instance", instanceName))

	// Create instance object
	instance := &types.Instance{
		ID:          uuid.New().String(),
		Name:        instanceName,
		Ordinal:     ordinal,
		Namespace:   service.Namespace,
		ServiceName: service.Name,
		ServiceID:   service.ID,
		NodeID:      c.NodeID(),
		Status:      types.InstanceStatusPending,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
		Metadata:    &types.InstanceMetadata{},
	}

	copyServiceSpec(instance, service)

	instance.Metadata.RestartCount, instance.Metadata.RestartStreak = c.restartsOf(ctx, service, instanceName)

	// Save instance to store
	if err := c.store.Create(ctx, types.ResourceTypeInstance, service.Namespace, instance.ID, instance); err != nil {
		return nil, fmt.Errorf("failed to create instance in store: %w", err)
	}

	if err := c.runCreateAttempt(ctx, service, instance, false); err != nil {
		return nil, err
	}
	return instance, nil
}

// copyServiceSpec copies onto the instance what its container is created with
// and reached by. A retry must repeat it: the spec may have changed since the
// failed attempt, and traffic is sent to the ports stored here.
func copyServiceSpec(instance *types.Instance, service *types.Service) {
	// Denormalize the parent service's user labels onto the instance so they
	// become queryable LogQL stream dimensions (e.g. {app="web"}) and the
	// substrate for future affinity/topology-spread scheduling. A copy keeps the
	// instance independent of later mutations to the service spec.
	//
	// TODO(scheduler): once a placement scheduler CHOOSES a node (today
	// NodeID is always this node's own identity), merge the chosen Node's
	// topology labels here too, so instances carry region/zone for
	// region-aware log queries and spread.
	instance.Labels = nil
	if len(service.Labels) > 0 {
		instance.Labels = make(map[string]string, len(service.Labels))
		for k, v := range service.Labels {
			instance.Labels[k] = v
		}
	}

	// Propagate resolved resource constraints from service to instance
	// Use a pointer so runners can access limits/requests directly
	instance.Resources = &service.Resources

	// Propagate SecurityContext from service to instance so the runner
	// can apply seccomp / capabilities / privileged to the main
	// container. Init steps carry their own SecurityContext.
	instance.SecurityContext = service.SecurityContext

	// Ports and expose spec, for the runner, endpoints and later status.
	if instance.Metadata == nil {
		instance.Metadata = &types.InstanceMetadata{}
	}
	instance.Metadata.Ports = append([]types.ServicePort(nil), service.Ports...)
	instance.Metadata.Expose = service.Expose

	// The TEMPLATE generation, which a scale doesn't raise: a later scale-up
	// must not make this instance look stale. It is also the version an
	// attempt started from.
	instance.Metadata.ServiceGeneration = 0
	if service.Metadata != nil {
		instance.Metadata.ServiceGeneration = service.Metadata.TemplateGeneration
	}
}

// RetryCreateInstance re-runs the CreateInstance pipeline against an
// existing instance record (same UUID, same Name) that previously
// failed in a stuck-in-create state (Status=Failed,
// ContainerEverCreatedAt==nil). Called by the reconciler when a
// stuck record's NextCreateAttemptAt backoff has elapsed.
//
// Resets transient state (Status→Pending, StatusMessage, failure reason,
// init step states if no steps are left, NextCreateAttemptAt) before re-running the create
// pipeline. CreateAttempts goes on, so the backoff and the Stalled threshold
// see the history, unless the record was last tried for an older version.
func (c *Controller) RetryCreateInstance(ctx context.Context, service *types.Service, instance *types.Instance) error {
	if instance == nil {
		return fmt.Errorf("retry: nil instance")
	}
	c.logger.Info("Retrying create on stuck-in-create instance",
		log.Str("service", service.Name),
		log.Str("instance", instance.Name),
		log.Str("id", instance.ID),
		log.Int("attempt", instance.CreateAttempts+1))

	applyInstanceStatus(instance, types.InstanceStatusPending, "", "")
	instance.NextCreateAttemptAt = nil
	instance.FailureReason = ""
	if len(service.InitSteps) == 0 {
		// Nothing would replace them. Otherwise the steps are listed afresh,
		// from what the last attempt told the cast.
		instance.InitStates = nil
	}
	if WaitsForCurrentVersion(service, instance) {
		instance.CreateAttempts = 0
	}
	if err := c.store.Update(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, instance); err != nil {
		return fmt.Errorf("reset instance for retry: %w", err)
	}

	// A previous attempt that failed at Start left its container behind.
	// Remove it before creating another, or every retry adds a container
	// for the same instance. If it cannot be removed, give up on this
	// attempt with the ID still recorded, so the next retry tries again.
	// This runs after the reset write so a failure counts against the
	// attempt budget the caller set (an operator restart resets it to 0).
	if instance.ContainerID != "" {
		if err := c.removeFailedAttemptContainer(ctx, instance); err != nil {
			// The current version's failure, or it would be retried at once
			// every time. The record stays Failed, so the container it may
			// still have isn't taken for one of this version.
			if instance.Metadata != nil && service.Metadata != nil {
				instance.Metadata.ServiceGeneration = service.Metadata.TemplateGeneration
			}
			c.recordCreateFailure(ctx, instance, err, err.reason)
			return err
		}
	}

	// Only now: a container that is still running keeps the spec it has.
	copyServiceSpec(instance, service)
	return c.runCreateAttempt(ctx, service, instance, true)
}

// failIfOutdated ends an attempt for a version the service has moved on from.
func (c *Controller) failIfOutdated(ctx context.Context, instance *types.Instance) error {
	if !c.supersededAttempt(ctx, instance) {
		return nil
	}
	err := fmt.Errorf("not started: %w", errNewerVersion)
	c.recordCreateFailure(ctx, instance, err, classifyCreateError(err))
	return err
}

// createContainer has the runner create the instance's container, unless the
// service moved on while the init steps ran.
func (c *Controller) createContainer(ctx context.Context, r runner.Runner, instance *types.Instance) error {
	if err := c.failIfOutdated(ctx, instance); err != nil {
		return err
	}
	if err := r.Create(ctx, instance); err != nil {
		wrapped := fmt.Errorf("failed to create instance: %w", err)
		c.recordCreateFailure(ctx, instance, wrapped, classifyCreateError(wrapped))
		return wrapped
	}
	return nil
}

// runCreateAttempt is the shared body of CreateInstance and
// RetryCreateInstance — everything after the instance record exists
// in the store. Walks the create pipeline (runner lookup → env →
// mounts → init steps → runner.Create → ContainerEverCreatedAt
// stamp → runner.Start → Running). Its failures go through
// recordCreateFailure so the reason lands on the record and backoff
// is scheduled; a write that fails for lack of disk space doesn't.
func (c *Controller) runCreateAttempt(ctx context.Context, service *types.Service, instance *types.Instance, retry bool) error {
	// A pass that began before the service changed would start every replica
	// it creates with the old spec, init steps and all.
	if err := c.failIfOutdated(ctx, instance); err != nil {
		return err
	}

	// Create instance based on runtime
	serviceRunner, err := c.runnerManager.GetServiceRunner(service)
	if err != nil {
		wrapped := fmt.Errorf("failed to get runner for service: %w", err)
		c.recordCreateFailure(ctx, instance, wrapped, classifyCreateError(wrapped))
		return wrapped
	}

	// Set the runner type for the instance
	instance.Runner = serviceRunner.Type()

	// Build environment variables and interpolate secret:/config: values
	envVars, secrets, err := c.env.resolveEnvVars(ctx, service, instance)
	if err != nil {
		wrapped := fmt.Errorf("failed to prepare environment variables: %w", err)
		c.recordCreateFailure(ctx, instance, wrapped, classifyCreateError(wrapped))
		return wrapped
	}
	c.logger.Debug("Prepared environment variables",
		log.Str("instance", instance.Name),
		log.Int("env_var_count", len(envVars)))

	// Set environment variables in the instance
	instance.Environment = envVars

	// Resolve secret and config mounts for this instance
	if err := c.resolveMounts(ctx, service, instance); err != nil {
		wrapped := fmt.Errorf("failed to resolve secret and config mounts: %w", err)
		c.recordCreateFailure(ctx, instance, wrapped, classifyCreateError(wrapped))
		return wrapped
	}

	c.releaseDroppedClaims(ctx, instance, retry)

	for _, mount := range instance.Metadata.SecretMounts {
		secrets = slices.AppendSeq(secrets, maps.Values(mount.Data))
	}
	serviceRunner = secretHidingRunner{serviceRunner, secrets, service}

	// Store original image for future compatibility checks
	if service.Image != "" {
		if instance.Metadata == nil {
			instance.Metadata = &types.InstanceMetadata{}
		}
		instance.Metadata.Image = service.Image
		instance.Metadata.ImagePull = service.ImagePull
		instance.Metadata.ImagePullAnonymous = service.ImagePullAnonymous
	}

	// Propagate the main container's command/args so the runner can
	// override the image's ENTRYPOINT/CMD (Kubernetes semantics:
	// command → Entrypoint, args → Cmd). Empty values leave the
	// image's baked-in defaults in place. See pkg/runner/docker/runner.go.
	if instance.Metadata == nil {
		instance.Metadata = &types.InstanceMetadata{}
	}
	instance.Metadata.Command = service.Command
	instance.Metadata.Args = slices.Clone(service.Args)

	// Run init steps before the main container is created (RUNE-121).
	// On failure this sets instance.Status=Failed and returns an error.
	if err := c.runInitSteps(ctx, serviceRunner, service, instance); err != nil {
		c.recordCreateFailure(ctx, instance, err, classifyCreateError(err))
		return err
	}

	// Update instance with pending status
	instance.Status = types.InstanceStatusStarting
	if err := c.store.Update(ctx, types.ResourceTypeInstance, service.Namespace, instance.ID, instance); err != nil {
		// The disk may have filled up since the attempt began. A container
		// created now could not be recorded.
		if errors.Is(err, store.ErrDiskSpace) {
			return err
		}
		c.logger.Error("Failed to update instance status",
			log.Str("instance", instance.ID),
			log.Err(err))
	}

	if err := c.createContainer(ctx, serviceRunner, instance); err != nil {
		return err
	}

	// Stamp the first-success marker so the reconciler can tell apart
	// "container vanished" (recreate is correct) from "create never
	// succeeded" (recreate would just churn — keep retrying the same
	// record). Set once; never cleared.
	if instance.ContainerEverCreatedAt == nil {
		now := time.Now()
		instance.ContainerEverCreatedAt = &now
	}

	// Persist ContainerID on its own before Start: a Start failure replaces
	// the in-memory record with the stored one, and without the ID the next
	// retry cannot find this container to remove it. The stamp above stays
	// in memory only — persisting it would turn a stuck-in-create record
	// into a broken one that is torn down and recreated every tick.
	c.persistContainerID(ctx, instance)

	// Start the instance
	if err := serviceRunner.Start(ctx, instance); err != nil {
		wrapped := fmt.Errorf("failed to start instance: %w", err)
		c.recordCreateFailure(ctx, instance, wrapped, classifyCreateError(wrapped))
		return wrapped
	}

	// Status transition after a successful container start.
	//
	// Without a readiness probe we promote straight to Running — that's
	// what "the runtime accepted the container" means in the absence of
	// any other signal.
	//
	// With a readiness probe we hold at Starting until the health
	// controller observes the first readiness pass and promotes us. The
	// previous behaviour (always flip to Running on runner.Start
	// success) was operator-confusing on services like prod/gateway
	// that show `Running` for ~30s while the app boots, then get
	// SIGKILL'd by the liveness probe — the "Running" status was real
	// but didn't mean "ready to serve traffic." Matches K8s semantics
	// where Pod.Phase=Running ≠ Ready.
	if service.Health != nil && service.Health.Readiness != nil {
		applyInstanceStatus(instance, types.InstanceStatusStarting, "", "Waiting for readiness probe")
		c.emit(types.EventLevelInfo, instance, "", "Container started; waiting for readiness probe")
	} else {
		applyInstanceStatus(instance, types.InstanceStatusRunning, "", "Created successfully")
		c.emit(types.EventLevelInfo, instance, "", "Instance running")
	}
	instance.CreateAttempts = 0
	instance.NextCreateAttemptAt = nil
	if err := c.recordStarted(ctx, instance); err != nil {
		c.logger.Error("Failed to update instance status",
			log.Str("instance", instance.ID),
			log.Err(err))
	}

	// Networking data plane (RUNE-063): republish service endpoints +
	// per-node identity table now that this instance is Running and
	// has a ContainerIP recorded by the runner.
	c.republishService(ctx, service)
	c.republishLocalInstances(ctx)

	return nil
}

// recordStarted stores an instance whose container has just started. It tries
// again if another write gets in between, such as one that records the new
// container's address: nothing would ever move the instance on from Starting.
func (c *Controller) recordStarted(ctx context.Context, instance *types.Instance) error {
	var stored types.Instance
	err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &stored, func() error {
		switch stored.Status {
		case types.InstanceStatusTerminating, types.InstanceStatusDeleted, types.InstanceStatusFailed:
			// Deleted or restarted meanwhile, so it must not come back. That
			// it has a container is still noted, or a Failed one would be
			// taken for an instance that never got any, and never replaced.
			stored.ContainerID = instance.ContainerID
			stored.ContainerEverCreatedAt = instance.ContainerEverCreatedAt
		default:
			stored = *instance
		}
		return nil
	})
	if err == nil {
		instance.Status, instance.StatusMessage = stored.Status, stored.StatusMessage
	}
	return err
}

func (c *Controller) persistContainerID(ctx context.Context, instance *types.Instance) {
	if instance.ContainerID == "" {
		return
	}
	var fresh types.Instance
	if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
		fresh.ContainerID = instance.ContainerID
		return nil
	}, store.WithReconciler()); err != nil {
		c.logger.Warn("Failed to persist container ID",
			log.Str("instance", instance.ID),
			log.Str("container_id", instance.ContainerID),
			log.Err(err))
	}
}

// staleContainerError is why a retry could not clear the previous
// attempt's container.
type staleContainerError struct {
	reason string
	err    error
}

func (e *staleContainerError) Error() string { return e.err.Error() }
func (e *staleContainerError) Unwrap() error { return e.err }

// removeFailedAttemptContainer removes the container recorded on
// instance.ContainerID, and only that one. A container that no longer
// exists counts as removed; a running one is left alone, since a failed
// Start should never have produced one and deleting it would kill
// whatever it is doing.
func (c *Controller) removeFailedAttemptContainer(ctx context.Context, instance *types.Instance) *staleContainerError {
	containerID := instance.ContainerID
	r, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return &staleContainerError{"PreviousContainerRemoveFailed", fmt.Errorf("remove container %s from failed attempt: %w", containerID, err)}
	}

	// Status may re-resolve the container through its instance label and
	// rewrite the ID and IP, so ask on a copy: a changed ID means the
	// recorded container is gone.
	probe := *instance
	if instance.Metadata != nil {
		md := *instance.Metadata
		probe.Metadata = &md
	}
	if status, err := r.Status(ctx, &probe); err == nil &&
		status == types.InstanceStatusRunning && probe.ContainerID == containerID {
		return &staleContainerError{"PreviousContainerRunning", fmt.Errorf(
			"container %s from a failed start attempt is running; stop or remove it to let the instance retry", containerID)}
	}

	// force=false: the runtime refuses to remove a container that started
	// after the check above.
	if err := r.Remove(ctx, instance, false); err != nil && !errdefs.IsNotFound(err) {
		return &staleContainerError{"PreviousContainerRemoveFailed", fmt.Errorf("remove container %s from failed attempt: %w", containerID, err)}
	}
	instance.ContainerID = ""
	return nil
}

// RecreateInstance destroys an existing instance and creates a new one with the same name
func (c *Controller) RecreateInstance(ctx context.Context, service *types.Service, existingInstance *types.Instance) (*types.Instance, error) {
	instanceName := existingInstance.Name
	c.logger.Info("Recreating instance",
		log.Str("service", service.Name),
		log.Str("namespace", service.Namespace),
		log.Str("instance", instanceName))

	// Delete the existing instance
	if err := c.RetireInstance(ctx, existingInstance, true); err != nil {
		return nil, fmt.Errorf("failed to delete instance for recreation: %w", err)
	}

	// Create a new instance — same logical slot, so carry the ordinal forward.
	return c.CreateInstance(ctx, service, instanceName, existingInstance.Ordinal)
}

// UpdateInstance updates an existing instance
func (c *Controller) UpdateInstance(ctx context.Context, service *types.Service, instance *types.Instance) error {
	c.logger.Debug("Checking instance for updates",
		log.Str("instance", instance.ID),
		log.Str("service", service.Name))

	// Get current runner for this instance
	runner, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return fmt.Errorf("failed to get runner for instance: %w", err)
	}

	// Classify the instance against the current service definition.
	//
	// Only BROKEN instances get the recreation error here. An OUTDATED
	// instance is serving fine and its replacement is the update budget's
	// decision, not this function's (RUNE-042 §6.3): UpdateInstance is
	// called on every reconcile for every surviving instance, so returning
	// the recreation error for outdated ones would destroy them through this
	// path regardless of any budget — the budget would govern nothing.
	//
	// A STALE one is left to the reconciler for the same reason, and gets
	// its in-place updates until then.
	verdict := c.ClassifyInstance(ctx, instance, service)
	switch verdict.Class {
	case CompatBroken:
		c.logger.Info("Instance is broken, recreation required",
			log.Str("instance", instance.ID),
			log.Str("service", service.Name),
			log.Str("reason", verdict.Reason))
		// Stop and return an error indicating that recreation is needed;
		// the caller handles the recreation.
		return fmt.Errorf("instance %s requires recreation to update: %s", instance.ID, verdict.Reason)
	case CompatOutdated:
		c.logger.Debug("Instance is outdated; leaving replacement to the update planner",
			log.Str("instance", instance.ID),
			log.Str("service", service.Name),
			log.Str("reason", verdict.Reason))
		return nil
	case CompatUnknown:
		// The template could be outdated, and stamping it as current below
		// would keep the old container for good.
		return fmt.Errorf("%w: %s: %s", ErrUnknownState, instance.ID, verdict.Reason)
	}

	// For compatible instances, we can apply in-place updates
	// First check if instance is running
	status, err := runner.Status(ctx, instance)
	if err != nil {
		return fmt.Errorf("failed to get instance status: %w", err)
	}

	// Check if the instance is in a state that can be updated
	if status != types.InstanceStatusRunning {
		c.logger.Info("Instance is not in a state that can be updated in-place",
			log.Str("instance", instance.ID),
			log.Str("currentStatus", string(status)))
		return fmt.Errorf("instance %s is in state %s and cannot be updated in-place", instance.ID, status)
	}

	// Apply updates to the instance object
	instanceUpdated := false

	// Update environment variables (only adding/modifying, not removing)
	envVarsUpdated := false
	envVars, err := c.prepareEnvVars(ctx, service, instance)
	if err != nil {
		return fmt.Errorf("failed to prepare environment variables: %w", err)
	}
	for key, value := range envVars {
		// Skip internal RUNE environment variables for comparison
		if len(key) > 5 && key[:5] == "RUNE_" {
			continue
		}

		// Check if this is a new or changed env var
		currentValue, exists := instance.Environment[key]
		if !exists || currentValue != value {
			if instance.Environment == nil {
				instance.Environment = make(map[string]string)
			}
			instance.Environment[key] = value
			envVarsUpdated = true
		}
	}

	if envVarsUpdated {
		c.logger.Debug("Environment variables updated",
			log.Str("instance", instance.ID))
		instanceUpdated = true
	}

	// Update status message if needed
	if instance.StatusMessage == "" || instance.StatusMessage == "Created" {
		instance.StatusMessage = "Updated"
		instanceUpdated = true
	}

	// Update the stored service generation
	if instance.Metadata == nil {
		instance.Metadata = &types.InstanceMetadata{}
	}

	// Check if the service TEMPLATE generation has changed. Instances key on
	// TemplateGeneration (not Generation, which also bumps on scale) so this
	// in-place sync only fires on genuine template drift (issue #142).
	generationUpdated := instance.Metadata.ServiceGeneration != service.Metadata.TemplateGeneration
	if generationUpdated {
		instance.Metadata.ServiceGeneration = service.Metadata.TemplateGeneration
		instanceUpdated = true
		c.logger.Debug("Updating service template generation in instance",
			log.Str("instance", instance.ID),
			log.Int64("template_generation", service.Metadata.TemplateGeneration))
	}

	// Update timestamp only if we made meaningful changes
	if instanceUpdated {
		instance.UpdatedAt = time.Now()
	}

	// If we've made any updates to the instance object, save it back to the
	// store. Apply ONLY the spec-sync fields, atomically, on the fresh record —
	// and skip entirely if the instance is no longer Running (e.g. the health
	// controller just marked it Failed). A full-object write here would revert
	// that concurrent status transition, resurrecting a Failed instance
	// (RFC #129 Phase 1c). This in-place update is defined only for Running
	// instances anyway (checked against the runner above).
	if instanceUpdated {
		var fresh types.Instance
		if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
			if fresh.Status != types.InstanceStatusRunning {
				return store.ErrSkipUpdate
			}
			fresh.Environment = instance.Environment
			if fresh.Metadata == nil {
				fresh.Metadata = &types.InstanceMetadata{}
			}
			fresh.Metadata.ServiceGeneration = instance.Metadata.ServiceGeneration
			fresh.StatusMessage = instance.StatusMessage
			fresh.UpdatedAt = instance.UpdatedAt
			return nil
		}, store.WithReconciler()); err != nil {
			return fmt.Errorf("failed to update instance in store: %w", err)
		}
		c.logger.Info("Instance updated successfully",
			log.Str("instance", instance.ID),
			log.Str("service", service.Name))
	} else {
		c.logger.Debug("No changes needed for instance",
			log.Str("instance", instance.ID))
	}

	return nil
}

// StopInstance stops an instance but keeps it in the store
func (c *Controller) StopInstance(ctx context.Context, instance *types.Instance) error {
	defer c.teardowns.begin(instance.ID)()
	c.logger.Info("Stopping instance",
		log.Str("instance", instance.ID))

	// Get the runner for this instance
	runner, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return fmt.Errorf("failed to get runner for instance: %w", err)
	}

	// Withdraw from the dataplane BEFORE stopping (RUNE-042 §4, Phase 0):
	// flip to Terminating so republishService excludes this instance,
	// publish the shrunken endpoint set, drain, and only then SIGTERM. On
	// runner failure the flip is reverted below so the record keeps telling
	// the truth (the container is still running). Batch teardowns
	// (WithdrawServiceInstances) pre-flip and take one shared drain, which
	// makes wasServing false here and skips the per-instance wait.
	wasServing := instance.Status == types.InstanceStatusRunning
	var owningService *types.Service
	if wasServing {
		var fresh types.Instance
		if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
			if fresh.Status != types.InstanceStatusRunning {
				return store.ErrSkipUpdate
			}
			fresh.Status = types.InstanceStatusTerminating
			fresh.StatusMessage = "Stopping"
			fresh.UpdatedAt = time.Now()
			return nil
		}); err != nil {
			c.logger.Warn("Failed to mark instance Terminating before stop",
				log.Str("instance", instance.ID),
				log.Err(err))
		} else {
			instance.Status = types.InstanceStatusTerminating
		}
		if instance.ServiceName != "" {
			var svc types.Service
			if err := c.store.Get(ctx, types.ResourceTypeService, instance.Namespace, instance.ServiceName, &svc); err == nil {
				owningService = &svc
				c.republishService(ctx, owningService)
				c.republishLocalInstances(ctx)
			}
		}
	}
	c.drainAfterWithdraw(ctx, owningService, wasServing, instance.ID)

	// Stop the instance with the runner
	if err := runner.Stop(ctx, instance, 10*time.Second); err != nil {
		c.logger.Error("Failed to stop instance with runner",
			log.Str("instance", instance.ID),
			log.Err(err))
		// Revert the withdrawal flip: the container is still running and
		// the record must say so. Best-effort — the next reconcile
		// converges either way — and the republish restores the endpoint.
		if wasServing {
			var fresh types.Instance
			if rerr := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
				if fresh.Status != types.InstanceStatusTerminating {
					return store.ErrSkipUpdate
				}
				fresh.Status = types.InstanceStatusRunning
				fresh.StatusMessage = "Stop failed; still running"
				fresh.UpdatedAt = time.Now()
				return nil
			}); rerr == nil {
				instance.Status = types.InstanceStatusRunning
				c.republishServiceByInstance(ctx, instance)
				c.republishLocalInstances(ctx)
			}
		}
		return fmt.Errorf("failed to stop instance: %w", err)
	}

	// Update instance status to stopped — write ONLY the status fields atomically
	// on the fresh record so a concurrent health promotion / status write is not
	// clobbered (RFC #129 Phase 1c).
	originalStatus := instance.Status
	now := time.Now()
	var fresh types.Instance
	if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
		fresh.Status = types.InstanceStatusStopped
		fresh.StatusMessage = "Stopped by user"
		fresh.UpdatedAt = now
		return nil
	}); err != nil {
		c.logger.Error("Failed to update instance status",
			log.Str("instance", instance.ID),
			log.Str("from", string(originalStatus)),
			log.Str("to", string(types.InstanceStatusStopped)),
			log.Err(err))
		return fmt.Errorf("failed to update instance status: %w", err)
	}
	// Reflect on the caller's copy for consistency.
	instance.Status = types.InstanceStatusStopped
	instance.StatusMessage = "Stopped by user"
	instance.UpdatedAt = now

	c.logger.Info("Instance stopped successfully",
		log.Str("instance", instance.ID))
	c.republishServiceByInstance(ctx, instance)
	c.republishLocalInstances(ctx)
	return nil
}

// DeleteInstance marks an instance for deletion and cleans up runner resources
func (c *Controller) DeleteInstance(ctx context.Context, instance *types.Instance) error {
	return c.deleteInstance(ctx, instance, deleteAnyway)
}

// ifStillRunning is what a teardown does with an instance whose container could
// be neither stopped nor removed.
type ifStillRunning int

const (
	deleteAnyway ifStillRunning = iota
	putBack
	leaveTerminating // FinishTeardown tries again
)

// ErrInstanceKept is what TryDeleteInstance returns for an instance it left
// as it was.
var ErrInstanceKept = errors.New("its container could be neither stopped nor removed")

// TryDeleteInstance is DeleteInstance for a teardown that can wait. If the
// container could be neither stopped nor removed, it may still be running, so
// the instance goes back to what it was. Any other error is DeleteInstance's,
// and the instance is gone.
func (c *Controller) TryDeleteInstance(ctx context.Context, instance *types.Instance) error {
	return c.deleteInstance(ctx, instance, putBack)
}

// RetireInstance is DeleteInstance for an instance that is to be replaced. It
// returns ErrInstanceKept if another teardown of it is still running. With
// keepIfRunning, it also does if the container could be neither stopped nor
// removed, and the instance stays Terminating then.
func (c *Controller) RetireInstance(ctx context.Context, instance *types.Instance, keepIfRunning bool) error {
	// Once runed is stopping, it gets no answer about any container and takes
	// them all for broken.
	if err := ctx.Err(); err != nil {
		return err
	}
	end, ok := c.teardowns.beginAlone(instance.ID)
	if !ok {
		return ErrInstanceKept
	}
	defer end()

	// A restart can have stopped it since the caller read it.
	current, err := c.store.GetInstanceByID(ctx, instance.Namespace, instance.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read instance: %w", err)
	}
	if !current.CountsTowardScale() {
		return nil
	}
	*instance = *current
	mode := deleteAnyway
	if keepIfRunning {
		mode = leaveTerminating
	}
	return c.deleteInstance(ctx, instance, mode)
}

func (c *Controller) deleteInstance(ctx context.Context, instance *types.Instance, stillRunning ifStillRunning) error {
	defer c.teardowns.begin(instance.ID)()
	c.logger.Info("Marking instance for deletion",
		log.Str("instance", instance.ID),
		log.Str("namespace", instance.Namespace),
		log.Str("service", instance.ServiceName))

	// Whether traffic could have been routed here: only Running instances
	// are ever published to the dataplane (republishService filters on
	// Status), so anything else was already absent from the endpoint set.
	// Captured before the Terminating flip below overwrites it. Batch
	// teardowns (WithdrawServiceInstances) pre-flip to Terminating and take
	// one shared drain, which makes this false and skips the per-instance
	// wait here.
	wasServing := instance.Status == types.InstanceStatusRunning
	prevStatus, prevMessage := instance.Status, instance.StatusMessage

	// Flip to Terminating immediately so `rune get instances` shows
	// the truth ("this is being torn down") instead of Running during
	// the runner.Stop graceful-shutdown window (up to 10s here).
	// Best-effort; a store error doesn't block the teardown — the
	// final Status=Deleted write below is the authoritative one. Only
	// flip from non-terminal states (don't resurrect a Failed/Stalled
	// tombstone into Terminating).
	//
	// One that may be kept isn't marked twice. Each write makes the service
	// reconcile again, so retries would follow each other without a pause.
	if instance.Status != types.InstanceStatusDeleted &&
		instance.Status != types.InstanceStatusFailed &&
		instance.Status != types.InstanceStatusStalled &&
		(stillRunning == deleteAnyway || instance.Status != types.InstanceStatusTerminating) {
		instance.Status = types.InstanceStatusTerminating
		instance.StatusMessage = "Stopping and removing container"
		instance.UpdatedAt = time.Now()
		if err := c.store.Update(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, instance); err != nil {
			c.logger.Warn("Failed to mark instance Terminating before teardown",
				log.Str("instance", instance.ID),
				log.Err(err))
		}
	}

	// Withdraw from the dataplane BEFORE stopping the container (RUNE-042
	// §4, Phase 0). The Terminating flip above already makes this instance
	// ineligible for the endpoint set — publish that fact while the
	// container can still serve, then give in-flight requests the drain
	// window. The old order (stop first, withdraw at the end) handed new
	// connections to a dying container on every teardown; the republish at
	// the end of this function stays as an idempotent backstop.
	var owningService *types.Service
	if instance.ServiceName != "" {
		var svc types.Service
		if err := c.store.Get(ctx, types.ResourceTypeService, instance.Namespace, instance.ServiceName, &svc); err == nil {
			owningService = &svc
		}
	}
	if wasServing && owningService != nil {
		c.republishService(ctx, owningService)
		c.republishLocalInstances(ctx)
	}
	c.drainAfterWithdraw(ctx, owningService, wasServing, instance.ID)

	// Snapshot the container's stdout/stderr before we tear it down,
	// so `rune logs <id>` and the service-level tombstone fallback
	// can serve them after the container is gone. Best-effort; no-op
	// for instances that never had a container.
	c.snapshotInstanceLogs(ctx, instance)

	failedToStop, failedToRemove, err := c.stopAndRemove(ctx, instance)
	if stillRunning != deleteAnyway && failedToStop && failedToRemove {
		if stillRunning == putBack {
			c.undoTeardown(ctx, owningService, instance, prevStatus, prevMessage)
		} else {
			c.explainKept(ctx, instance)
		}
		return ErrInstanceKept
	}
	if err != nil {
		return err
	}

	// Mark the instance as deleted in the store
	originalStatus := instance.Status
	instance.Status = types.InstanceStatusDeleted
	instance.StatusMessage = "Marked for deletion"
	instance.UpdatedAt = time.Now()

	// Store the deletion timestamp for garbage collection
	if instance.Metadata == nil {
		instance.Metadata = &types.InstanceMetadata{}
	}
	deletionTimestamp := time.Now()
	instance.Metadata.DeletionTimestamp = &deletionTimestamp

	if err := c.store.Update(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, instance); err != nil {
		c.logger.Error("Failed to mark instance as deleted",
			log.Str("instance", instance.ID),
			log.Str("from", string(originalStatus)),
			log.Str("to", string(instance.Status)),
			log.Err(err))
	} else {
		c.logger.Info("Instance marked as deleted successfully",
			log.Json("instance", instance.ID))

	}

	// Networking data plane (RUNE-063): drop this instance from the
	// service's published endpoint set and from the local identity
	// table.
	c.republishServiceByInstance(ctx, instance)
	c.republishLocalInstances(ctx)

	// Report any runner errors
	return teardownError(failedToStop, failedToRemove)
}

func teardownError(failedToStop, failedToRemove bool) error {
	if failedToStop && failedToRemove {
		return fmt.Errorf("failed to both stop and remove instance; instance marked as deleted but resources may remain")
	}

	if failedToStop {
		return fmt.Errorf("failed to stop instance; instance marked as deleted but may still be running")
	}

	if failedToRemove {
		return fmt.Errorf("failed to remove instance; instance marked as deleted but resources may remain")
	}

	return nil
}

// stopAndRemove tears down the instance's container and says which part of it
// failed. A container that is already gone needs neither. An error means
// neither could be tried.
func (c *Controller) stopAndRemove(ctx context.Context, instance *types.Instance) (failedToStop, failedToRemove bool, err error) {
	runner, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return true, true, fmt.Errorf("failed to get runner for instance: %w", err)
	}
	if err := runner.Stop(ctx, instance, 10*time.Second); err != nil && !errdefs.IsNotFound(err) {
		c.logger.Debug("Failed to stop instance with runner",
			log.Str("instance", instance.ID),
			log.Err(err))
		failedToStop = true
	}
	if err := runner.Remove(ctx, instance, true); err != nil && !errdefs.IsNotFound(err) {
		c.logger.Debug("Failed to remove instance with runner",
			log.Str("instance", instance.ID),
			log.Err(err))
		failedToRemove = true
	}
	return failedToStop, failedToRemove, nil
}

// explainKept says on the instance why it doesn't go away, as its replacement
// waits for that. It does so only once: each write makes the service reconcile
// again.
func (c *Controller) explainKept(ctx context.Context, instance *types.Instance) {
	const why = "Its container can be neither stopped nor removed. Trying again."
	var fresh types.Instance
	changed := false
	if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
		changed = fresh.Status == types.InstanceStatusTerminating && fresh.StatusMessage != why
		if !changed {
			return store.ErrSkipUpdate
		}
		fresh.StatusMessage = why
		fresh.UpdatedAt = time.Now()
		return nil
	}); err != nil {
		c.logger.Warn("Failed to record why an instance is kept",
			log.Str("instance", instance.ID), log.Err(err))
		return
	}
	if changed {
		c.emit(types.EventLevelWarn, instance, "StopFailed", why+" No replacement starts until then.")
	}
}

// undoTeardown puts an instance marked Terminating back into service.
func (c *Controller) undoTeardown(ctx context.Context, service *types.Service, instance *types.Instance, status types.InstanceStatus, message string) {
	if status == types.InstanceStatusTerminating {
		return // the teardown was another's, so there is nothing to undo
	}
	var fresh types.Instance
	if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
		if fresh.Status != types.InstanceStatusTerminating {
			return store.ErrSkipUpdate
		}
		fresh.Status, fresh.StatusMessage, fresh.UpdatedAt = status, message, time.Now()
		return nil
	}); err != nil {
		c.logger.Error("Failed to put instance back after a failed teardown",
			log.Str("instance", instance.ID), log.Err(err))
		return
	}
	instance.Status, instance.StatusMessage = status, message
	c.republishService(ctx, service)
	c.republishLocalInstances(ctx)
}

// RestartInstance stops an instance, if the service's restart policy allows it,
// so that the reconciler replaces it. It returns ErrInstanceKept if another
// teardown of it is still running.
func (c *Controller) RestartInstance(ctx context.Context, instance *types.Instance, reason RestartReason) error {
	c.logger.Info("Restarting instance",
		log.Str("instance", instance.ID),
		log.Str("reason", string(reason)))

	end, ok := c.teardowns.beginAlone(instance.ID)
	if !ok {
		// Whoever tears it down also sees to its replacement. A second one
		// could write to the same volume.
		c.logger.Info("Skipping restart: instance is already being torn down",
			log.Str("instance", instance.ID))
		return ErrInstanceKept
	}
	defer end()

	// First, verify the instance still exists and is in a valid state
	currentInstance, err := c.store.GetInstanceByID(ctx, instance.Namespace, instance.ID)
	if err != nil {
		return fmt.Errorf("instance no longer exists: %w", err)
	}

	// Without a container there is nothing to stop. The reconciler retries
	// these in place, and an operator's `rune restart` re-arms them.
	if currentInstance.ContainerEverCreatedAt == nil &&
		(currentInstance.Status == types.InstanceStatusFailed ||
			currentInstance.Status == types.InstanceStatusStalled) {
		return nil
	}

	// Check if the instance is in a state that can be restarted
	if currentInstance.Status == types.InstanceStatusDeleted ||
		currentInstance.Status == types.InstanceStatusFailed {
		c.logger.Info("Instance is in terminal state, skipping restart",
			log.Str("instance", instance.ID),
			log.Str("status", string(currentInstance.Status)))
		return nil
	}

	// Get the service to check its restart policy
	var service types.Service
	if err := c.store.Get(ctx, types.ResourceTypeService, instance.Namespace, instance.ServiceName, &service); err != nil {
		return fmt.Errorf("failed to get service for restart policy: %w", err)
	}

	// Never resurrect an instance for a service that's being torn down
	// (RFC #129 Phase 4): the reconcileDeletion cascade is removing these
	// instances, and a health-triggered replacement here would race it and
	// leave an orphan the (now-retired) store-orphan sweep used to catch.
	if serviceBeingDeleted(&service) {
		c.logger.Info("Skipping restart: service is being deleted",
			log.Str("instance", instance.ID), log.Str("service", service.Name))
		return nil
	}

	// Check the restart policy
	restartPolicy := types.RestartPolicyAlways // Default to Always
	if service.RestartPolicy != "" {
		restartPolicy = service.RestartPolicy
	}

	// Implement restart policy
	switch restartPolicy {
	case types.RestartPolicyNever:
		// No automatic restarts allowed
		c.logger.Info("Skipping restart due to 'Never' policy",
			log.Str("instance", instance.ID),
			log.Str("reason", string(reason)))
		return nil

	case types.RestartPolicyOnFailure:
		// Only restart if the reason is a failure or health check issue
		isFailureRelated := reason == RestartReasonFailure || reason == RestartReasonHealthCheckFailure
		if !isFailureRelated {
			c.logger.Info("Skipping restart due to 'OnFailure' policy with non-failure reason",
				log.Str("instance", instance.ID),
				log.Str("reason", string(reason)))
			return nil
		}
	}

	// Get the appropriate runner
	runner, err := c.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return fmt.Errorf("failed to get runner for restart: %w", err)
	}

	// Asked before the container is stopped. The check can also have failed
	// because it had already ended by itself.
	if reason == RestartReasonHealthCheckFailure {
		if ended, _ := c.recordExit(ctx, currentInstance); !ended {
			c.emit(types.EventLevelError, currentInstance, eventHealthCheckFailed, "its health check failed")
		}
	}

	// Withdraw from the dataplane BEFORE stopping (RUNE-042 §4/§6.3): the
	// liveness-restart path had the same stop-before-withdraw defect as
	// DeleteInstance — new connections kept landing on the container being
	// restarted. Flip to Terminating (the tombstone write below moves it on
	// to Failed), publish the shrunken endpoint set, and give in-flight
	// requests the drain window.
	wasServing := currentInstance.Status == types.InstanceStatusRunning
	var fresh types.Instance
	if err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &fresh, func() error {
		if !fresh.CountsTowardScale() {
			return store.ErrSkipUpdate
		}
		fresh.Status = types.InstanceStatusTerminating
		fresh.StatusMessage = "Restarting; draining connections"
		// Recorded now, so that the replacement still counts as a restart if
		// runed is killed before the container has stopped.
		fresh.FailureReason = string(reason)
		fresh.UpdatedAt = time.Now()
		return nil
	}, store.WithHealthController()); err != nil {
		return fmt.Errorf("mark instance Terminating before restart: %w", err)
	}
	if wasServing {
		c.republishService(ctx, &service)
		c.republishLocalInstances(ctx)
	}
	c.drainAfterWithdraw(ctx, &service, wasServing, instance.ID)

	// Stop the failing container but keep it, for its logs. If that fails, it
	// may still be running and writing to its volumes, so the instance stays
	// Terminating: the reconciler finishes the teardown before it creates a
	// replacement.
	stopTimeout := 10 * time.Second
	if err := runner.Stop(ctx, instance, stopTimeout); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("stop instance for a restart: %w", err)
	}

	// Mark the instance Failed in place: same UUID, same Name, container still
	// addressable via instance.ContainerID. Postmortem (rune logs,
	// rune exec --debug) keeps working until the retention GC sweeps it.
	//
	// This write is also what makes the reconciler create the replacement. It
	// alone does: two parts of Rune that each fill the empty slot start two
	// containers, on the same volume if it has one.
	if err := c.markInstanceFailedInPlace(ctx, &service, instance, reason); err != nil {
		return err
	}
	c.dropOlderRecords(ctx, instance)
	c.logger.Info("Instance stopped for a restart",
		log.Str("instance", instance.ID),
		log.Str("reason", string(reason)))
	return nil
}

// CollectRunningInstances gathers all running instances from all runners, and
// says which runners could not tell.
func (c *Controller) CollectRunningInstances(ctx context.Context) (map[string]*RunningInstance, []types.RunnerType, error) {
	instances := make(map[string]*RunningInstance)
	var unknown []types.RunnerType

	// Collect instances from docker runner
	dockerRunner, err := c.runnerManager.GetDockerRunner()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get docker runner: %w", err)
	}
	dockerInstances, err := dockerRunner.List(ctx, "")
	if err != nil {
		c.logger.Error("Failed to list docker instances", log.Err(err))
		unknown = append(unknown, types.RunnerTypeDocker)
		// Continue with other runners even if one fails
	} else {
		for _, instance := range dockerInstances {
			instances[instance.ID] = &RunningInstance{
				Instance:   instance,
				IsOrphaned: true, // Mark as orphaned initially, will be updated during reconciliation
				Runner:     dockerRunner.Type(),
			}
		}
	}

	// Collect instances from process runner
	processRunner, err := c.runnerManager.GetProcessRunner()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get process runner: %w", err)
	}
	processInstances, err := processRunner.List(ctx, "")
	if err != nil {
		c.logger.Error("Failed to list process instances", log.Err(err))
		unknown = append(unknown, types.RunnerTypeProcess)
		// Continue with other runners even if one fails
	} else {
		for _, instance := range processInstances {
			instances[instance.ID] = &RunningInstance{
				Instance:   instance,
				IsOrphaned: true, // Mark as orphaned initially, will be updated during reconciliation
				Runner:     processRunner.Type(),
			}
		}
	}

	return instances, unknown, nil
}

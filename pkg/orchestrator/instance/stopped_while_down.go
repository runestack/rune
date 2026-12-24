package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// StoppedWhileDownListTimeout bounds how long runed's start waits for Docker.
// The API opens only after it.
const StoppedWhileDownListTimeout = 5 * time.Second

// ReasonStoppedWhileDown is the status reason of an instance whose container
// stopped while runed was not running.
const ReasonStoppedWhileDown = "ContainerStopped"

// MarkStoppedWhileDown marks Pending the instances of this node whose
// container stopped while runed was not running, as every container does in a
// reboot, and republishes their services' endpoints. Their records still say
// Running, and until each service's next reconcile they would be shown as
// ready and receive traffic. Only records created before since are looked at:
// anything newer was written by this runed, which knows.
//
// told is false if Docker or the store could not be asked. Nothing is written then: runed
// knows nothing, and withdrawing every endpoint would turn a slow Docker into
// an outage. It returns the services it changed.
func (c *Controller) MarkStoppedWhileDown(ctx context.Context, since time.Time) (changed []*types.Service, told bool, err error) {
	if _, err := c.runnerManager.GetDockerRunner(); err != nil {
		return nil, false, nil
	}
	// The store first: a record that changes after it was read is skipped by
	// the write, so a container created between the two reads is never taken
	// for one that has gone.
	listedAt := time.Now()
	var all []types.Instance
	if err := c.store.ListAll(ctx, types.ResourceTypeInstance, &all); err != nil {
		return nil, false, fmt.Errorf("list instances: %w", err)
	}
	listCtx, cancel := context.WithTimeout(ctx, StoppedWhileDownListTimeout)
	listed, unknown, err := c.CollectRunningInstances(listCtx)
	cancel()
	if err != nil || slices.Contains(unknown, types.RunnerTypeDocker) {
		return nil, false, nil
	}

	changed, err = c.markAllStoppedWhileDown(ctx, all, listed, since, listedAt)
	// These ask Docker again, and runed doesn't open its API until they are
	// done. Run out of time, they publish nothing: the dataplane keeps what it
	// has until the reconciler publishes.
	pubCtx, cancel := context.WithTimeout(ctx, StoppedWhileDownListTimeout)
	defer cancel()
	for _, svc := range changed {
		c.republishService(pubCtx, svc)
	}
	if len(changed) > 0 {
		c.republishLocalInstances(pubCtx)
	}
	return changed, true, err
}

// markAllStoppedWhileDown stops at a full disk, and returns the services
// changed until then.
func (c *Controller) markAllStoppedWhileDown(ctx context.Context, all []types.Instance, listed map[string]*RunningInstance, since, listedAt time.Time) ([]*types.Service, error) {
	dockerRunner, _ := c.runnerManager.GetDockerRunner()
	var changed []*types.Service
	seen := map[string]bool{}
	for i := range all {
		inst := &all[i]
		if !c.stoppedWhileDown(inst, listed, since) {
			continue
		}
		if r, err := c.runnerManager.GetInstanceRunner(inst); err != nil || r != dockerRunner {
			continue
		}
		marked, err := c.markStoppedWhileDown(ctx, inst, listedAt)
		if errors.Is(err, store.ErrDiskSpace) {
			return changed, err
		}
		if err != nil {
			c.logger.Warn("Failed to mark instance whose container stopped while runed was down",
				log.Str("instance", inst.ID), log.Err(err))
			continue
		}
		key := inst.Namespace + "/" + inst.ServiceName
		if !marked || seen[key] {
			continue
		}
		seen[key] = true
		var svc types.Service
		if err := c.store.Get(ctx, types.ResourceTypeService, inst.Namespace, inst.ServiceName, &svc); err == nil {
			changed = append(changed, &svc)
		}
	}
	return changed, nil
}

// stoppedWhileDown tells whether inst claims to serve on this node although
// the runner lists its container as ended, or not at all. A paused,
// restarting or merely created container is left to the reconciler.
func (c *Controller) stoppedWhileDown(inst *types.Instance, listed map[string]*RunningInstance, since time.Time) bool {
	if inst.Status != types.InstanceStatusRunning && inst.Status != types.InstanceStatusStarting {
		return false
	}
	// A record without a node is from before there could be another.
	if (inst.NodeID != c.NodeID() && inst.NodeID != "") || inst.ContainerID == "" || !inst.CreatedAt.Before(since) {
		return false
	}
	run := listed[inst.ID]
	if run == nil || run.Instance == nil {
		return true
	}
	if run.Instance.ContainerID != inst.ContainerID {
		return false
	}
	switch run.Instance.Status {
	case types.InstanceStatusStopped, types.InstanceStatusFailed, types.InstanceStatusExited:
		return true
	}
	return false
}

func (c *Controller) markStoppedWhileDown(ctx context.Context, inst *types.Instance, listedAt time.Time) (bool, error) {
	marked := false
	var fresh types.Instance
	err := c.store.UpdateFunc(ctx, types.ResourceTypeInstance, inst.Namespace, inst.ID, &fresh, func() error {
		marked = false
		// Anything written since the list knows better than the list.
		if fresh.Status != inst.Status || fresh.ContainerID != inst.ContainerID || fresh.UpdatedAt.After(listedAt) {
			return store.ErrSkipUpdate
		}
		applyInstanceStatus(&fresh, types.InstanceStatusPending, ReasonStoppedWhileDown,
			"Its container stopped while runed was down; it will be started again")
		marked = true
		return nil
	}, store.WithOrchestrator())
	if err != nil {
		return false, err
	}
	if marked {
		c.logger.Info("Instance's container stopped while runed was down",
			log.Str("instance", inst.ID), log.Str("service", inst.ServiceName))
	}
	return marked, nil
}

// beforeMain tells whether in's main container has yet to run. One whose
// container stopped while runed was down has run it, and may have written to
// its volumes: it counts as the Running record it was.
func beforeMain(in *types.Instance) bool {
	return in.Status == types.InstanceStatusInitializing ||
		(in.Status == types.InstanceStatusPending && !StoppedWhileDown(in))
}

// StoppedWhileDown tells whether in was marked Pending at start because its
// container stopped while runed was down.
func StoppedWhileDown(in *types.Instance) bool {
	return in.Status == types.InstanceStatusPending && in.StatusReason == ReasonStoppedWhileDown
}

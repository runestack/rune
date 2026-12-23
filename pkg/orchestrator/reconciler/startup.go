package reconciler

import (
	"context"
	"errors"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// startupCheckTimeout bounds how long runed's start waits for Docker. The API
// opens only after it.
const startupCheckTimeout = 5 * time.Second

// startupRetryInterval is how often a check that Docker could not answer is
// tried again.
var startupRetryInterval = 2 * time.Second

// checkStoppedWhileDown corrects the records of containers that stopped while
// runed was down, before anything reads them: the API, ingress and dataplane
// open only after Start returns. If Docker doesn't answer in time, or the disk
// is full, runed starts with the records as they are, and the check runs once
// as soon as it can.
func (r *Reconciler) checkStoppedWhileDown(ctx context.Context, since time.Time) {
	if r.markStoppedWhileDown(ctx, since, true) {
		return
	}
	r.logger.Warn("Could not check which containers stopped while runed was down; " +
		"services keep the status they had until Docker answers")
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for !r.markStoppedWhileDown(ctx, since, false) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(startupRetryInterval):
			}
		}
	}()
}

// markStoppedWhileDown tells whether the check ran. Before the workers start,
// it also sets the status of the services it changed, which otherwise waits
// for their reconcile; afterwards it leaves that to the reconcile, the only
// writer of a service's status then.
func (r *Reconciler) markStoppedWhileDown(ctx context.Context, since time.Time, beforeWorkers bool) bool {
	if beforeWorkers {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, startupCheckTimeout)
		defer cancel()
	} else if err := store.DiskGuardOf(r.store).AwaitWrite(ctx); err != nil {
		return ctx.Err() != nil
	}
	changed, told, err := r.instanceController.MarkStoppedWhileDown(store.RefuseWhenFull(ctx), since)
	if !told || errors.Is(err, store.ErrDiskSpace) {
		return false
	}
	if err != nil {
		r.logger.Warn("Could not check which containers stopped while runed was down", log.Err(err))
	}
	for _, svc := range changed {
		if beforeWorkers {
			r.showStoppedWhileDown(store.RefuseWhenFull(ctx), svc)
		}
		r.Enqueue(svc.Namespace, svc.Name)
	}
	return true
}

func (r *Reconciler) showStoppedWhileDown(ctx context.Context, service *types.Service) {
	if service.Status != types.ServiceStatusRunning || service.Update != nil {
		return
	}
	var all, live []types.Instance
	if err := r.store.List(ctx, types.ResourceTypeInstance, service.Namespace, &all); err != nil {
		return
	}
	for _, inst := range all {
		if inst.ServiceName == service.Name && inst.CountsTowardScale() {
			live = append(live, inst)
		}
	}
	if len(live) == 0 {
		return
	}
	if err := r.saveServiceStatus(ctx, service, rollUpStatus(service, live, nil, false), nil, false, false); err != nil {
		r.logger.Warn("Failed to update service status", log.Str("service", service.Name), log.Err(err))
	}
}

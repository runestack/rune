package service

import (
	"context"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/types"
)

// usageEnrichTimeout bounds the whole stats fan-out for one RPC. The first
// read for a container is a blocking two-sample docker read (1-2 s); later
// reads are one-shot (<10ms). Whatever isn't read in time stays unknown, so a
// wedged daemon can't stall list RPCs.
const usageEnrichTimeout = 3 * time.Second

// usageEnrichConcurrency caps parallel daemon calls so a large instance
// list doesn't open hundreds of docker API connections at once. It is high
// enough that a cold cache of a few dozen containers fits the timeout. The
// runner drops a sample unread for 10 minutes, so after a pause every read is
// such a first read again.
const usageEnrichConcurrency = 32

// enrichInstancesUsage attaches live resource usage (Instance.Usage) to
// every RUNNING instance whose runner implements runner.StatsProvider.
// Best-effort by design: failures and unsupported runners leave Usage nil
// (the dashboard renders that as unknown, not 0). Mutates the instances in
// place, and returns within usageEnrichTimeout even if a read ignores ctx.
func enrichInstancesUsage(ctx context.Context, rm manager.IRunnerManager, instances []*types.Instance, logger log.Logger) {
	if rm == nil || len(instances) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, usageEnrichTimeout)
	defer cancel()

	type result struct {
		inst  *types.Instance
		usage *types.InstanceUsage
	}
	// Buffered for every instance, so a read that outlives the timeout never
	// blocks; its result is dropped.
	results := make(chan result, len(instances))
	sem := make(chan struct{}, usageEnrichConcurrency)
	started := 0
	for _, inst := range instances {
		if inst == nil || inst.Status != types.InstanceStatusRunning || inst.ContainerID == "" {
			continue
		}
		r, err := rm.GetInstanceRunner(inst)
		if err != nil {
			continue
		}
		sp, ok := r.(runner.StatsProvider)
		if !ok {
			continue
		}
		started++
		go func(inst *types.Instance, sp runner.StatsProvider) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results <- result{inst, nil}
				return
			}
			u, err := sp.InstanceStats(ctx, inst)
			if err != nil {
				// Debug, not warn: races with container teardown are routine.
				if logger != nil {
					logger.Debug("instance stats unavailable",
						log.Str("instance", inst.ID), log.Err(err))
				}
				u = nil
			}
			results <- result{inst, u}
		}(inst, sp)
	}
	// Only this goroutine writes Usage, so callers can read it once this
	// returns, even while a late read is still running.
	apply := func(res result) {
		if res.usage != nil {
			res.inst.Usage = res.usage
		}
	}
	for ; started > 0; started-- {
		select {
		case res := <-results:
			apply(res)
		case <-ctx.Done():
			for { // keep what finished in time
				select {
				case res := <-results:
					apply(res)
				default:
					return
				}
			}
		}
	}
}

// enrichServicesUsage enriches the instances embedded on all the given
// services at once, so that they share one timeout rather than each taking
// its own in turn.
func enrichServicesUsage(ctx context.Context, rm manager.IRunnerManager, services []*types.Service, logger log.Logger) {
	var ptrs []*types.Instance
	for _, svc := range services {
		for i := range svc.Instances {
			ptrs = append(ptrs, &svc.Instances[i])
		}
	}
	enrichInstancesUsage(ctx, rm, ptrs, logger)
}

// enrichEmbeddedUsage is the []types.Instance (by-value slice) adapter for
// the instances ServiceService embeds on a Service. It builds element
// pointers so the enrichment mutates the slice in place.
func enrichEmbeddedUsage(ctx context.Context, rm manager.IRunnerManager, instances []types.Instance, logger log.Logger) {
	if len(instances) == 0 {
		return
	}
	ptrs := make([]*types.Instance, len(instances))
	for i := range instances {
		ptrs[i] = &instances[i]
	}
	enrichInstancesUsage(ctx, rm, ptrs, logger)
}

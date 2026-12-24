package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/types"
)

// slowStats takes delay per read, as Docker's first read of a container does.
// It reads hang's container only once release closes, ignoring ctx.
type slowStats struct {
	runner.Runner
	delay   time.Duration
	hang    string
	release chan struct{}
}

func (s *slowStats) InstanceStats(_ context.Context, inst *types.Instance) (*types.InstanceUsage, error) {
	if inst.ID == s.hang {
		<-s.release
	}
	select {
	case <-time.After(s.delay):
	case <-s.release:
	}
	return &types.InstanceUsage{CPUPercent: 1}, nil
}

func newSlowStats(t *testing.T, delay time.Duration, hang string) *slowStats {
	s := &slowStats{delay: delay, hang: hang, release: make(chan struct{})}
	t.Cleanup(func() { close(s.release) })
	return s
}

// servicesWithOneInstance gives n services, each with one running container.
func servicesWithOneInstance(n int) []*types.Service {
	services := make([]*types.Service, n)
	for i := range services {
		services[i] = &types.Service{Name: fmt.Sprintf("svc-%d", i), Instances: []types.Instance{{
			ID: fmt.Sprintf("inst-%d", i), Status: types.InstanceStatusRunning, ContainerID: fmt.Sprintf("c-%d", i),
		}}}
	}
	return services
}

func usageOf(services []*types.Service) (known int) {
	for _, svc := range services {
		for _, inst := range svc.Instances {
			if inst.Usage != nil {
				known++
			}
		}
	}
	return known
}

// Services share one limit, so twenty whose first reads take a second each
// all answer within it.
func TestEnrichServicesUsage_SharesOneLimit(t *testing.T) {
	services := servicesWithOneInstance(20)
	start := time.Now()
	enrichServicesUsage(context.Background(), manager.NewTestRunnerManager(newSlowStats(t, time.Second, "")), services, nil)
	if took := time.Since(start); took > usageEnrichTimeout {
		t.Fatalf("took %v, more than the limit of %v", took, usageEnrichTimeout)
	}
	if known := usageOf(services); known != 20 {
		t.Fatalf("usage known for %d of 20", known)
	}
}

// One read that hangs, even ignoring the limit, doesn't hold up the others or
// the answer.
func TestEnrichServicesUsage_OneHangs(t *testing.T) {
	services := servicesWithOneInstance(20)
	start := time.Now()
	enrichServicesUsage(context.Background(), manager.NewTestRunnerManager(newSlowStats(t, 100*time.Millisecond, "inst-3")), services, nil)
	if took := time.Since(start); took > usageEnrichTimeout+500*time.Millisecond {
		t.Fatalf("took %v", took)
	}
	if known := usageOf(services); known != 19 {
		t.Fatalf("usage known for %d, want all but the one that hangs", known)
	}
	if services[3].Instances[0].Usage != nil {
		t.Fatal("usage of the one that hangs")
	}
}

// With more containers than reads at a time and a Docker slower than the
// limit, waiting for a free slot ends with the limit too.
func TestEnrichServicesUsage_EndsWithItsLimitWhenAllAreSlow(t *testing.T) {
	services := servicesWithOneInstance(3 * usageEnrichConcurrency)
	start := time.Now()
	enrichServicesUsage(context.Background(), manager.NewTestRunnerManager(newSlowStats(t, 2*usageEnrichTimeout, "")), services, nil)
	if took := time.Since(start); took > usageEnrichTimeout+500*time.Millisecond {
		t.Fatalf("took %v", took)
	}
	if known := usageOf(services); known != 0 {
		t.Fatalf("usage known for %d", known)
	}
}

// Reads that finish in time count, even when more containers wait for a turn
// than the limit leaves time for.
func TestEnrichServicesUsage_KeepsWhatFinishedInTime(t *testing.T) {
	services := servicesWithOneInstance(4 * usageEnrichConcurrency)
	enrichServicesUsage(context.Background(), manager.NewTestRunnerManager(newSlowStats(t, 1200*time.Millisecond, "")), services, nil)
	// Two rounds of reads fit the limit; allow for a slow machine.
	if known := usageOf(services); known < usageEnrichConcurrency {
		t.Fatalf("usage known for %d, want at least %d", known, usageEnrichConcurrency)
	}
}

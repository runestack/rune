package health

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// These tests cover the liveness failure threshold and when a failing
// instance is stopped.

// seedHealthEntry injects a monitored instance directly (no monitor
// goroutine, no tickers) so tests drive updateHealthStatus/
// restartUnhealthy deterministically.
func seedHealthEntry(c *healthController, instance *types.Instance, service *types.Service) *instanceHealth {
	ih := &instanceHealth{instance: instance, service: service}
	c.mu.Lock()
	c.instances[instance.ID] = ih
	c.mu.Unlock()
	return ih
}

func livenessFailure() types.HealthCheckResult {
	return types.HealthCheckResult{
		Success:   false,
		Message:   "probe timed out",
		CheckTime: time.Now(),
		CheckType: "liveness",
	}
}

func TestLivenessFailureThresholdHonored(t *testing.T) {
	baseCtx, testStore, testRunner, hc := setupHealthController(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	require.NoError(t, hc.Start(ctx))
	defer hc.Stop()
	c := hc.(*healthController)

	service := &types.Service{
		ID:            "threshold-svc",
		Name:          "threshold-svc",
		Namespace:     "default",
		Runtime:       "container",
		RestartPolicy: types.RestartPolicyAlways,
		Health: &types.HealthCheck{
			Liveness: &types.Probe{
				Type:             "http",
				Port:             80,
				FailureThreshold: 5, // the previously-ignored knob
			},
		},
	}
	require.NoError(t, testStore.CreateService(ctx, service))

	instance := &types.Instance{
		ID:          "threshold-instance",
		Name:        "threshold-instance",
		Namespace:   "default",
		ServiceID:   service.ID,
		ServiceName: service.Name,
		Status:      types.InstanceStatusRunning,
		CreatedAt:   time.Now(),
	}
	require.NoError(t, testStore.CreateInstance(ctx, instance))
	seedHealthEntry(c, instance, service)

	// Failures 1-4: below the configured threshold — the old hardcoded
	// >=3 would already have restarted at the third.
	for i := 0; i < 4; i++ {
		c.updateHealthStatus(instance.ID, livenessFailure(), "liveness")
	}
	require.Empty(t, testRunner.GetStoppedInstances(),
		"restarted before the configured failureThreshold was reached")

	// Failure 5 crosses the threshold → restart fires.
	//
	// The restart is dispatched asynchronously: RestartInstance now drains
	// the instance from the dataplane before stopping it, and that sleep must
	// not be held under the health controller's global mutex (it would freeze
	// health monitoring and the reconcile workers node-wide). The decision and
	// its backoff bookkeeping are still synchronous — only the teardown is
	// handed off — so this waits for the effect rather than assuming it landed
	// before the call returned.
	c.updateHealthStatus(instance.ID, livenessFailure(), "liveness")
	require.Eventually(t, func() bool {
		for _, id := range testRunner.GetStoppedInstances() {
			if id == instance.ID {
				return true
			}
		}
		return false
	}, 3*time.Second, 10*time.Millisecond,
		"restart did not fire at the configured failureThreshold")
}

func TestLivenessFailureThresholdDefaultsToThree(t *testing.T) {
	require.Equal(t, 3, livenessFailureThreshold(nil))
	require.Equal(t, 3, livenessFailureThreshold(&types.Service{}))
	require.Equal(t, 3, livenessFailureThreshold(&types.Service{
		Health: &types.HealthCheck{Liveness: &types.Probe{}},
	}))
	require.Equal(t, 7, livenessFailureThreshold(&types.Service{
		Health: &types.HealthCheck{Liveness: &types.Probe{FailureThreshold: 7}},
	}))
}

// A slot that restarted moments ago is stopped at once all the same: the pause
// before it starts again is the reconciler's, as after a crash. Waiting here
// too would give a slot failing both ways two schedules.
func TestRestartsAtOnceWhateverTheHistory(t *testing.T) {
	baseCtx, testStore, testRunner, hc := setupHealthController(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	require.NoError(t, hc.Start(ctx))
	defer hc.Stop()
	c := hc.(*healthController)

	service := &types.Service{ID: "svc", Name: "svc", Namespace: "default", Runtime: "container"}
	require.NoError(t, testStore.CreateService(ctx, service))
	instance := &types.Instance{ID: "replacement", Name: "svc-0", Namespace: "default",
		ServiceID: service.ID, ServiceName: service.Name, Status: types.InstanceStatusRunning,
		CreatedAt: time.Now(), Metadata: &types.InstanceMetadata{RestartCount: 6, RestartStreak: 6}}
	require.NoError(t, testStore.CreateInstance(ctx, instance))
	ih := seedHealthEntry(c, instance, service)

	c.mu.Lock()
	err := c.restartUnhealthy(instance.ID, ih)
	c.mu.Unlock()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return slices.Contains(testRunner.GetStoppedInstances(), instance.ID)
	}, 3*time.Second, 10*time.Millisecond)
}

func TestHealthController_ItsWritesWaitForSpace(t *testing.T) {
	_, _, _, hc := setupHealthController(t)
	c := hc.(*healthController)
	require.NoError(t, hc.Start(context.Background()))
	defer func() { _ = hc.Stop() }()
	var free atomic.Uint64
	g := store.NewTestDiskGuard(&free)
	done := make(chan error, 1)
	go func() { done <- g.AwaitWrite(c.ctx) }()
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	free.Store(2000)
	require.NoError(t, <-done)
}

// While nothing can be written, the restart would fail after the instance has
// left the monitor, and nothing would look at it again.
func TestRestartWaitsWhileTheDiskIsFull(t *testing.T) {
	_, st, _, hc := setupHealthController(t)
	c := hc.(*healthController)
	var free atomic.Uint64
	st.SetDiskGuard(store.NewTestDiskGuard(&free))
	instance := &types.Instance{ID: "a", Name: "web-0", Namespace: "default", Status: types.InstanceStatusRunning, CreatedAt: time.Now()}
	require.NoError(t, hc.AddInstance(&types.Service{Name: "web", Namespace: "default"}, instance))

	c.mu.Lock()
	defer c.mu.Unlock()
	ih := c.instances[instance.ID]
	require.ErrorIs(t, c.restartUnhealthy(instance.ID, ih), errRestartDeferred)
	require.Contains(t, c.instances, instance.ID)
}

package service

import (
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/types/typestest"
	"github.com/stretchr/testify/assert"
)

func TestInstanceHealth_KnowsEveryStatus(t *testing.T) {
	for _, st := range typestest.InstanceStatuses(t) {
		hs, _ := instanceHealth(st)
		if st == types.InstanceStatusUnknown {
			// Never set by runed.
			assert.Equal(t, generated.HealthStatus_HEALTH_STATUS_UNKNOWN, hs)
			continue
		}
		assert.NotEqual(t, generated.HealthStatus_HEALTH_STATUS_UNKNOWN, hs, "%s has no health", st)
	}
	stalled, _ := instanceHealth(types.InstanceStatusStalled)
	assert.Equal(t, generated.HealthStatus_HEALTH_STATUS_UNHEALTHY, stalled)
	initializing, _ := instanceHealth(types.InstanceStatusInitializing)
	assert.Equal(t, generated.HealthStatus_HEALTH_STATUS_DEGRADED, initializing)
}

func TestSummarizeInstances_KnowsEveryStatus(t *testing.T) {
	uncounted := map[types.InstanceStatus]string{
		// Done and awaiting collection: a drain does not wait for them.
		types.InstanceStatusStopped: "", types.InstanceStatusExited: "", types.InstanceStatusDeleted: "",
		// Never set by runed.
		types.InstanceStatusUnknown: "",
	}
	for _, st := range typestest.InstanceStatuses(t) {
		s := summarizeInstances([]*types.Instance{{Name: "i", Status: st}})
		counted := s.running + s.pending + s.failed + s.stalled + s.terminating
		if _, ok := uncounted[st]; ok {
			assert.Zero(t, counted+s.live, "%s is counted", st)
			continue
		}
		assert.Equal(t, 1, counted, "%s is not counted", st)
	}
	s := summarizeInstances([]*types.Instance{{Name: "i", Status: types.InstanceStatusInitializing}})
	assert.Equal(t, 1, s.pending)
	assert.Equal(t, 1, s.live, "a drain waits for it")
}

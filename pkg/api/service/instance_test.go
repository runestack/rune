package service

import (
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

func TestMergeInstanceStatus_readinessGate(t *testing.T) {
	assert.Equal(t, types.InstanceStatusStarting,
		mergeInstanceStatus(types.InstanceStatusStarting, types.InstanceStatusRunning))
}

func TestMergeInstanceStatus_runningDrift(t *testing.T) {
	assert.Equal(t, types.InstanceStatusFailed,
		mergeInstanceStatus(types.InstanceStatusRunning, types.InstanceStatusFailed))
}

func TestMergeInstanceStatus_tombstone(t *testing.T) {
	assert.Equal(t, types.InstanceStatusFailed,
		mergeInstanceStatus(types.InstanceStatusFailed, types.InstanceStatusRunning))
}

func TestMergeInstanceStatus_agreement(t *testing.T) {
	assert.Equal(t, types.InstanceStatusRunning,
		mergeInstanceStatus(types.InstanceStatusRunning, types.InstanceStatusRunning))
}

// Neither has a container of its own that the runner could report on.
func TestMergeInstanceStatus_stalledAndInitializingStand(t *testing.T) {
	for _, stored := range []types.InstanceStatus{types.InstanceStatusStalled, types.InstanceStatusInitializing} {
		for _, observed := range []types.InstanceStatus{types.InstanceStatusRunning, types.InstanceStatusFailed, types.InstanceStatusStopped, types.InstanceStatusExited} {
			assert.Equal(t, stored, mergeInstanceStatus(stored, observed), "%s seen as %s", stored, observed)
		}
	}
}

// A kept record stays Failed, whatever its stopped container reports.
func TestMergeInstanceStatus_aKeptRecordStaysFailed(t *testing.T) {
	for _, observed := range []types.InstanceStatus{types.InstanceStatusRunning, types.InstanceStatusFailed, types.InstanceStatusStopped, types.InstanceStatusExited} {
		assert.Equal(t, types.InstanceStatusFailed, mergeInstanceStatus(types.InstanceStatusFailed, observed), "seen as %s", observed)
	}
}

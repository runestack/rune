package client

import (
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/types/typestest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstanceStatus_EveryStatusCrossesTheWire(t *testing.T) {
	for _, status := range typestest.InstanceStatuses(t) {
		wire := InstanceStatusToProto(status)
		if status == types.InstanceStatusUnknown {
			// Never sent: nothing in runed sets it.
			assert.Equal(t, generated.InstanceStatus_INSTANCE_STATUS_UNSPECIFIED, wire)
			continue
		}
		require.NotEqual(t, generated.InstanceStatus_INSTANCE_STATUS_UNSPECIFIED, wire, "%s has no wire value", status)
		assert.Equal(t, status, InstanceStatusFromProto(wire), "%s does not come back", status)
	}
}

func TestInstanceStatus_EveryWireValueReadsBack(t *testing.T) {
	for v := range generated.InstanceStatus_name {
		wire := generated.InstanceStatus(v)
		switch wire {
		case generated.InstanceStatus_INSTANCE_STATUS_UNSPECIFIED:
			assert.Equal(t, types.InstanceStatusPending, InstanceStatusFromProto(wire))
		case generated.InstanceStatus_INSTANCE_STATUS_STOPPING:
			// Never sent by any server.
			assert.Equal(t, types.InstanceStatusTerminating, InstanceStatusFromProto(wire))
		default:
			assert.Equal(t, wire, InstanceStatusToProto(InstanceStatusFromProto(wire)), "%s does not come back", wire)
		}
	}
}

// A CLI reading a value from a newer server shows Pending, which is also what
// a CLI from before Stalled, Terminating and Initializing had wire values
// shows for them.
func TestInstanceStatus_AValueFromANewerServerReadsAsPending(t *testing.T) {
	assert.Equal(t, types.InstanceStatusPending, InstanceStatusFromProto(generated.InstanceStatus(99)))
}

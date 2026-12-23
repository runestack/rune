package client

import (
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProtoRoundTrip_ServiceStatus(t *testing.T) {
	for stored, want := range map[types.ServiceStatus]types.ServiceStatus{
		types.ServiceStatusPending:   types.ServiceStatusPending,
		types.ServiceStatusRunning:   types.ServiceStatusRunning,
		types.ServiceStatusDeploying: types.ServiceStatusDeploying,
		types.ServiceStatusStopping:  types.ServiceStatusStopping,
		types.ServiceStatusFailed:    types.ServiceStatusFailed,
		types.ServiceStatusDeleted:   types.ServiceStatusDeleting,
		types.ServiceStatusDeleting:  types.ServiceStatusDeleting,
	} {
		got, err := ProtoToService(ServiceToProto(&types.Service{Name: "web", Status: stored}))
		require.NoError(t, err)
		assert.Equal(t, want, got.Status, stored)
	}
	got, err := ProtoToService(&generated.Service{Name: "web", Status: 99})
	require.NoError(t, err)
	assert.Equal(t, types.ServiceStatusPending, got.Status, "a value from a newer server")
}

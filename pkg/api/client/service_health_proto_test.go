package client

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/runestack/rune/pkg/types"
)

// The template hash tells a client whether a cast replaces running instances,
// so it must not change on the way.
func TestServiceProto_HealthRoundTrip(t *testing.T) {
	svc := &types.Service{
		Name: "db", Namespace: "prod", Image: "postgres:16", Runtime: types.RuntimeTypeContainer, Scale: 2,
		Health: &types.HealthCheck{
			Liveness:  &types.Probe{Type: "tcp", Port: 5432, InitialDelaySeconds: 1, IntervalSeconds: 2, TimeoutSeconds: 3, SuccessThreshold: 4, FailureThreshold: 5},
			Readiness: &types.Probe{Type: "exec", Command: []string{"pg_isready"}, InitialDelaySeconds: 6, IntervalSeconds: 7, TimeoutSeconds: 8, SuccessThreshold: 9, FailureThreshold: 10},
		},
	}
	got, err := ProtoToService(ServiceToProto(svc))
	assert.NoError(t, err)
	assert.Equal(t, svc.Health, got.Health)
	assert.Equal(t, svc.CalculateTemplateHash(), got.CalculateTemplateHash())
}

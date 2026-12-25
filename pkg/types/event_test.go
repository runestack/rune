package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Whoever may list instances may read the events this accepts.
func TestEvent_IsInstanceFailure(t *testing.T) {
	for _, tc := range []struct {
		kind, reason string
		level        EventLevel
		want         bool
	}{
		{"Instance", "InstanceCrashed", EventLevelError, true},
		{"Instance", "SecretMissing", EventLevelError, true},
		{"Instance", "InstanceLost", EventLevelWarn, true},
		{"Instance", "InstanceStoppedWhileDown", EventLevelWarn, true},
		{"Instance", "SecretMissing", EventLevelWarn, false}, // an attempt for an outdated version
		{"Instance", "InitStepSkipped", EventLevelWarn, false},
		{"Instance", "StopFailed", EventLevelWarn, false},
		{"Instance", "NotReady", EventLevelWarn, false},
		{"Instance", "Ready", EventLevelInfo, false},
		{"Instance", "", EventLevelInfo, false},
		{"instance", "InstanceCrashed", EventLevelError, false},
		{"Service", "UpdateStalled", EventLevelError, false},
		{"Service", "InstanceLost", EventLevelWarn, false},
		{"Volume", "ProvisionFailed", EventLevelError, false},
		{"Node", "UpgradeFailed", EventLevelError, false},
		{"AlertRule", "InstanceStoppedWhileDown", EventLevelError, false},
	} {
		e := Event{Kind: tc.kind, Reason: tc.reason, Level: tc.level}
		assert.Equal(t, tc.want, e.IsInstanceFailure(), "%s %s %s", tc.kind, tc.reason, tc.level)
	}
}

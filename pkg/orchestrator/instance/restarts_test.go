package instance

import (
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

// A failed instance is deleted when its retention ends, long after it was
// replaced. If its replacement's record is gone by then, it must not look as if
// it had just been restarted.
func TestRestarted_CountsFromTheFailureNotTheDeletion(t *testing.T) {
	now := time.Now()
	old, recent := now.Add(-time.Hour), now.Add(-time.Minute)
	inst := func(name string, failed *time.Time) types.Instance {
		return types.Instance{Name: name, Status: types.InstanceStatusDeleted, FailedAt: failed,
			FailureReason: string(RestartReasonHealthCheckFailure),
			Metadata:      &types.InstanceMetadata{DeletionTimestamp: &recent}}
	}
	got := Restarted([]types.Instance{inst("evicted", &old), inst("failed", &recent), inst("torn down", nil)}, now)
	var names []string
	for _, i := range got {
		names = append(names, i.Name)
	}
	assert.ElementsMatch(t, []string{"failed", "torn down"}, names)
}

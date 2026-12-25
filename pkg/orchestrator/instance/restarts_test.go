package instance

import (
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// The first restart doesn't wait; then 10 s, doubling, up to 5 minutes.
func TestRestartPause_Schedule(t *testing.T) {
	var got []time.Duration
	for n := 1; n <= 9; n++ {
		got = append(got, restartPause(n))
	}
	s := time.Second
	assert.Equal(t, []time.Duration{0, 10 * s, 20 * s, 40 * s, 80 * s, 160 * s, 300 * s, 300 * s, 300 * s}, got)
	assert.Equal(t, restartPauseMax, restartPause(1<<40), "no overflow")
}

func TestRestartAt(t *testing.T) {
	svc := &types.Service{Metadata: &types.ServiceMetadata{TemplateGeneration: 2}}
	ended := time.Now()
	inst := func(reason RestartReason, gen int64, streak int, ran time.Duration) *types.Instance {
		return &types.Instance{FailureReason: string(reason), FailedAt: &ended, CreatedAt: ended.Add(-ran),
			Metadata: &types.InstanceMetadata{ServiceGeneration: gen, RestartStreak: streak, RestartCount: 7}}
	}
	for name, tc := range map[string]struct {
		inst *types.Instance
		want time.Duration // -1 for none
	}{
		"crashed again soon":             {inst(RestartReasonFailure, 2, 1, time.Minute), 10 * time.Second},
		"health check failed again soon": {inst(RestartReasonHealthCheckFailure, 2, 3, time.Minute), 40 * time.Second},
		"ran long enough":                {inst(RestartReasonFailure, 2, 6, 11*time.Minute), -1},
		"an older version":               {inst(RestartReasonFailure, 1, 6, time.Minute), -1},
		"stopped for an update":          {inst(RestartReasonUpdate, 2, 6, time.Minute), -1},
		// Records written before the streak existed: the count alone doesn't
		// make it wait.
		"no streak recorded": {inst(RestartReasonHealthCheckFailure, 2, 0, time.Minute), -1},
	} {
		tc.inst.Status = types.InstanceStatusFailed
		t.Run(name, func(t *testing.T) {
			at := RestartAt(svc, tc.inst)
			if tc.want < 0 {
				assert.True(t, at.IsZero(), "no pause, got %v", at)
				return
			}
			assert.Equal(t, ended.Add(tc.want), at)
		})
	}

	// Still being stopped: the pause counts from now on.
	stopping := inst(RestartReasonHealthCheckFailure, 2, 1, time.Minute)
	stopping.FailedAt, stopping.Status = nil, types.InstanceStatusTerminating
	before := time.Now()
	at := RestartAt(svc, stopping)
	assert.False(t, at.Before(before.Add(10*time.Second)), "got %v", at)
}

// The longest pause ends while the instance still counts as waiting for its
// replacement: past that, its slot would be filled at once, as a new one.
func TestRestarted_RemembersThroughTheLongestPause(t *testing.T) {
	now := time.Now()
	ended := now.Add(-restartPauseMax + time.Second)
	inst := types.Instance{ID: "a", Name: "api-0", Status: types.InstanceStatusFailed, FailedAt: &ended,
		CreatedAt: ended.Add(-time.Minute), FailureReason: string(RestartReasonFailure),
		Metadata: &types.InstanceMetadata{RestartStreak: 20}}
	assert.Len(t, Restarted([]types.Instance{inst}, now), 1)
	assert.True(t, RestartAt(&types.Service{}, &inst).After(now), "still paused")
}

// After the clock was set back, a record that ended a slot lies in the future,
// also one deleted while it was stopped for a restart, which has no FailedAt.
func TestPullBack_MovesTheTimesOfAnEndedRecordToNow(t *testing.T) {
	now := time.Now()
	ahead := now.Add(time.Hour)
	at := func() *time.Time { t := ahead; return &t }
	kept := types.Instance{Status: types.InstanceStatusFailed, FailedAt: at(), CreatedAt: ahead, UpdatedAt: ahead}
	deleted := types.Instance{Status: types.InstanceStatusDeleted, CreatedAt: ahead, UpdatedAt: ahead,
		FailureReason: string(RestartReasonHealthCheckFailure), Metadata: &types.InstanceMetadata{DeletionTimestamp: at()}}
	running := types.Instance{Status: types.InstanceStatusRunning, CreatedAt: ahead, UpdatedAt: ahead}

	require.True(t, PullBack(&kept, now))
	assert.Equal(t, now, *kept.FailedAt)
	assert.Equal(t, now, kept.CreatedAt)
	require.True(t, PullBack(&deleted, now))
	assert.Equal(t, now, *deleted.Metadata.DeletionTimestamp)
	ended, ok := stoppedForRestart(&deleted, now)
	assert.True(t, ok)
	assert.Equal(t, now, ended)
	assert.False(t, PullBack(&running, now), "a live one isn't the clock's to move")
	assert.False(t, PullBack(&kept, now), "once")
}

package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// While Docker restarts, or runed stops, a status call fails although the
// container runs. Nothing may be replaced, added or removed because of that.
func TestReconcile_LeavesInstancesAloneWithoutAnAnswer(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, st, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			sr.gone = true
			sr.CreatedInstances = nil // the seeded ones
			if !stateful {
				svc.Scale = 4
			}
			svc.Metadata.TemplateGeneration = 2 // an update is under way
			svc.Update = &types.UpdateStatus{TemplateGeneration: 2, Desired: svc.Scale, Outdated: 3, StartedAt: time.Now(), LastProgressAt: time.Now()}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))

			sr.noAnswer = context.Canceled
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Empty(t, sr.CreatedInstances)
			assert.Zero(t, sr.stops)
			live := liveInstances(t, ctx, st)
			require.Len(t, live, 3)
			for _, inst := range live {
				assert.Equal(t, types.InstanceStatusRunning, inst.Status)
			}
			var after types.Service
			require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", svc.Name, &after))
			require.NotNil(t, after.Update, "the update isn't complete")
			assert.Equal(t, 3, after.Update.Outdated)

			sr.noAnswer = nil
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.NotEmpty(t, sr.CreatedInstances, "goes on once Docker answers")
		})
	}
}

// Docker knowing no such container is an answer.
func TestReconcile_ReplacesAContainerThatIsGone(t *testing.T) {
	for name, stateful := range map[string]bool{"stateful": true, "stateless": false} {
		t.Run(name, func(t *testing.T) {
			ctx, _, sr, r, svc := repairFixture(t, stateful)
			sr.stale = map[string]string{}
			sr.gone = true
			sr.CreatedInstances = nil
			delete(sr.Instances, "api-1")
			delete(sr.StatusResults, "api-1")
			require.NoError(t, r.reconcileService(ctx, svc))
			assert.Len(t, sr.CreatedInstances, 1)
		})
	}
}

// A replacement waits for a container that may be running. Pending is how the
// runner lists one that was created and never started.
func TestMayBeRunning(t *testing.T) {
	for status, want := range map[types.InstanceStatus]bool{
		types.InstanceStatusRunning: true,
		"":                          true, // paused, say
		types.InstanceStatusPending: false,
		types.InstanceStatusStopped: false,
		types.InstanceStatusFailed:  false,
		types.InstanceStatusExited:  false,
	} {
		assert.Equal(t, want, mayBeRunning(&types.Instance{Status: status}), "%q", status)
	}
}

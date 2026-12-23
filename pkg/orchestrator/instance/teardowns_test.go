package instance

import (
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The caller's copy can be older than the end of the teardown it shows.
func TestFinishTeardown_OnlyTakesAbandonedOnes(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	inst := &types.Instance{ID: "a", Name: "a", Namespace: "default", Status: types.InstanceStatusFailed, UpdatedAt: time.Now()}
	require.NoError(t, ts.CreateInstance(ctx, inst))
	seen := *inst
	seen.Status = types.InstanceStatusTerminating

	done, err := c.FinishTeardown(ctx, &seen, true)
	require.NoError(t, err)
	assert.False(t, done, "it was marked failed meanwhile")

	gone := seen
	gone.ID = "gone"
	done, err = c.FinishTeardown(ctx, &gone, true)
	require.NoError(t, err)
	assert.False(t, done)

	inst.Status = types.InstanceStatusTerminating
	require.NoError(t, ts.Update(ctx, types.ResourceTypeInstance, "default", "a", inst))
	end, endToo := c.teardowns.begin("a"), c.teardowns.begin("a")
	for _, f := range []func(){end, endToo} {
		done, err = c.FinishTeardown(ctx, &seen, true)
		require.NoError(t, err)
		assert.False(t, done, "somebody is on it")
		assert.Empty(t, tr.RemovedInstances)
		f()
	}
	done, err = c.FinishTeardown(ctx, &seen, true)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, []string{"a"}, tr.RemovedInstances)
	assert.Empty(t, c.teardowns.running)
}

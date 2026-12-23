package cmd

import (
	"bytes"
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The wait follows the service's scale: a stop ends it, naming the command
// that starts the service again, and another scale changes what it counts.
func TestRestartScale(t *testing.T) {
	scale, changed, err := restartScale(&types.Service{Name: "web", Scale: 3}, 3, "prod")
	require.NoError(t, err)
	assert.Equal(t, 3, scale)
	assert.Empty(t, changed)

	for _, now := range []int{1, 5} {
		scale, changed, err = restartScale(&types.Service{Name: "web", Scale: now}, 3, "prod")
		require.NoError(t, err)
		assert.Equal(t, now, scale)
		assert.Contains(t, changed, "web was scaled to")
	}

	_, _, err = restartScale(&types.Service{Name: "web", Scale: 0}, 3, "prod")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the service was stopped")
	assert.Contains(t, err.Error(), "rune restart web -n prod")
}

func TestPhaseRenderer_SetTarget(t *testing.T) {
	var out bytes.Buffer
	r := newPhaseRendererFor("Restarting", 3, &out, false)
	r.start()
	r.setTarget(5)
	r.update(2, 3)
	r.finish(false, "")
	assert.Contains(t, out.String(), "2/5 ready")
}

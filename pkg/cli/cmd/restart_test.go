package cmd

import (
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stop during a restart ends the wait at once, naming the command that
// starts the service again.
func TestRestartStopped(t *testing.T) {
	require.NoError(t, restartStopped(&types.Service{Name: "web", Scale: 3}, "prod"))
	err := restartStopped(&types.Service{Name: "web", Scale: 0}, "prod")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the service was stopped")
	assert.Contains(t, err.Error(), "rune restart web -n prod")
}

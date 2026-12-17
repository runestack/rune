package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

// An exit code of 0 must not look like an unknown one.
func TestProtoEvents_WhyAnInstanceEnded(t *testing.T) {
	zero := int32(0)
	out := protoEvents([]types.Event{
		{Service: "api", TemplateGeneration: 7, ExitCode: &zero},
		{Service: "api"},
	})
	require.Len(t, out, 2)
	assert.Equal(t, "api", out[0].GetService())
	assert.Equal(t, int64(7), out[0].GetTemplateGeneration())
	require.NotNil(t, out[0].ExitCode)
	assert.Zero(t, *out[0].ExitCode)
	assert.Nil(t, out[1].ExitCode)
}

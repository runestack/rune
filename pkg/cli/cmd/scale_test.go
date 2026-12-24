package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// runScale refuses bad input before it dials the server.
func TestRunScale_RejectsBadInput(t *testing.T) {
	orig := scaleMode
	t.Cleanup(func() { scaleMode = orig })
	for _, c := range []struct{ replicas, mode, want string }{
		{"abc", "immediate", "invalid replicas value"},
		{"-1", "immediate", "replicas must be a non-negative integer"},
		{"3", "fast", "invalid scaling mode: fast (must be 'immediate' or 'gradual')"},
	} {
		scaleMode = c.mode
		assert.ErrorContains(t, runScale(nil, []string{"web", c.replicas}), c.want, "%s replicas, %s mode", c.replicas, c.mode)
	}
}

func TestScaleCommand_Defaults(t *testing.T) {
	for flag, want := range map[string]string{
		"mode":                "immediate",
		"step":                "1",
		"interval":            "30s",
		"detach":              "false",
		"timeout":             "5m0s",
		"no-progress-timeout": "0s",
	} {
		f := scaleCmd.Flags().Lookup(flag)
		if assert.NotNil(t, f, flag) {
			assert.Equal(t, want, f.DefValue, flag)
		}
	}
}

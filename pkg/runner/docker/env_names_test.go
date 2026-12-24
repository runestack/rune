package docker

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	runetypes "github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContainerConfig_RefusesNamesDockerRefuses(t *testing.T) {
	r := makeInitTestRunner()
	step := runetypes.InitStep{Name: "prepare", Image: "i", Command: "true"}
	for _, name := range []string{"", "=A", "A\x00B"} {
		bad := map[string]string{name: "hunter2value"}

		inst := makeInstanceWithMounts()
		inst.Environment = bad
		_, _, mainErr := r.instanceToContainerConfig(inst)
		_, _, parentErr := r.initStepToContainerConfig(inst, step)

		own := step
		own.Env = bad
		_, _, stepErr := r.initStepToContainerConfig(makeInstanceWithMounts(), own)

		for where, err := range map[string]error{"main": mainErr, "inherited by a step": parentErr, "step": stepErr} {
			require.Error(t, err, "%s: %q", where, name)
			assert.NotContains(t, err.Error(), "hunter2value")
		}
	}
}

// Docker accepts this, so a service stored with it may be running.
func TestContainerConfig_KeepsNameWithEqualsInside(t *testing.T) {
	inst := makeInstanceWithMounts()
	inst.Environment = map[string]string{"A=B": "c"}
	cfg, _, err := makeInitTestRunner().instanceToContainerConfig(inst)
	require.NoError(t, err)
	assert.Equal(t, []string{"A=B=c"}, cfg.Env)
}

func TestExec_RefusesNamesDockerRefuses(t *testing.T) {
	for _, name := range []string{"", "=A", "A\x00B"} {
		// The client expects no call.
		_, err := NewDockerExecStream(context.Background(), new(MockDockerClient), "c", "i",
			runner.ExecOptions{Command: []string{"true"}, Env: map[string]string{name: "hunter2value"}}, log.NewTestLogger())
		require.ErrorContains(t, err, "env: a variable", "%q", name)
		assert.NotContains(t, err.Error(), "hunter2value")
	}
}

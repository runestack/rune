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
	for _, name := range []string{"", "=A", "A\x00B"} {
		// Docker's own error repeats a value of any length.
		for _, value := range []string{"hunter2value", "4829"} {
			for where, err := range configErrors(map[string]string{name: value}) {
				require.Error(t, err, "%s: %q", where, name)
				assert.Contains(t, err.Error(), "env: a variable", where)
				assert.NotContains(t, err.Error(), value, where)
			}
		}
	}
}

func configErrors(env map[string]string) map[string]error {
	r := makeInitTestRunner()
	step := runetypes.InitStep{Name: "prepare", Image: "i", Command: "true"}

	inst := makeInstanceWithMounts()
	inst.Environment = env
	_, _, mainErr := r.instanceToContainerConfig(inst)
	_, _, inheritedErr := r.initStepToContainerConfig(inst, step)

	step.Env = env
	_, _, stepErr := r.initStepToContainerConfig(makeInstanceWithMounts(), step)
	return map[string]error{"main": mainErr, "inherited by a step": inheritedErr, "step": stepErr}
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

package instance

import (
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A value typed into a name must not get into the error, which is stored.
func TestPrepareEnvVars_ErrorsDontRepeatValuesInNames(t *testing.T) {
	ctx, testStore, _, controller := setupTestController(t)
	require.NoError(t, repos.NewSecretRepo(testStore).CreateRef(ctx, types.FormatRef(types.ResourceTypeSecret, "default", "s"),
		&types.Secret{ID: "s", Name: "s", Namespace: "default", Data: map[string]string{"PASSWORD=hunter2value": "x"}}))
	for want, service := range map[string]*types.Service{
		"from envFrom": {EnvFrom: []types.EnvFromSource{{SecretName: "s", Namespace: "default"}}},
		"interpolate":  {Env: map[string]string{"PASSWORD=hunter2value": "{{secret:gone/a}}"}},
	} {
		service.Name, service.Namespace = "web", "default"
		_, err := controller.prepareEnvVars(ctx, service, &types.Instance{ID: "i"})
		require.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "hunter2value")
	}

	service := &types.Service{Runtime: "docker", Image: "i", Env: map[string]string{"PASSWORD=hunter2value": "x"}, Metadata: &types.ServiceMetadata{}}
	v := classifyObserved(&types.Instance{ContainerID: "c", Metadata: &types.InstanceMetadata{Image: "i"}}, service, instanceObservation{}, log.NewTestLogger())
	assert.Contains(t, v.Reason, "changed or missing")
	assert.NotContains(t, v.Reason, "hunter2value")
}

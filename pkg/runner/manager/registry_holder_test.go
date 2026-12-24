package manager

import (
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The image puller's config comes from the in-memory resolved-registries holder
// when startup set it, never viper — so a resolved secret can't reach the puller
// via viper's plaintext docker.registries. Only a node that never ran the
// resolver (holder nil) falls back to viper.
func TestGetDockerConfig_PrefersResolvedHolderOverViper(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	SetResolvedRegistries(nil)
	t.Cleanup(func() { SetResolvedRegistries(nil) })

	viper.Set("docker.registries", []map[string]any{
		{"name": "from-viper", "registry": "v.example.com"},
	})

	// Holder set → the puller uses it, not viper.
	SetResolvedRegistries([]map[string]any{
		{"name": "from-holder", "registry": "h.example.com"},
	})
	cfg := getDockerConfig()
	require.Len(t, cfg.Registries, 1)
	assert.Equal(t, "from-holder", cfg.Registries[0].Name)

	// Holder cleared (resolver never ran) → viper fallback.
	SetResolvedRegistries(nil)
	cfg = getDockerConfig()
	require.Len(t, cfg.Registries, 1)
	assert.Equal(t, "from-viper", cfg.Registries[0].Name)
}

package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/docker/docker/client"
	"github.com/runestack/rune/pkg/log"
	runetypes "github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A registry may repeat the login it refuses.
func TestPullImage_HidesTheLoginInErrors(t *testing.T) {
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"message": `unauthorized: deployer with "hunter2&value", sent ` + r.Header.Get("X-Registry-Auth"),
		})
	}))
	defer docker.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://"+docker.Listener.Addr().String()), client.WithVersion("1.41"))
	require.NoError(t, err)

	auth := newAuthTestRunner(t, RegistryConfig{Registry: "ghcr.io", Auth: RegistryAuth{Type: "basic", Username: "deployer", Password: "hunter2&value"}})
	r := &DockerRunner{client: cli, logger: log.NewTestLogger(), config: auth.config, auth: auth}

	err = r.pullImage(context.Background(), "ghcr.io/org/app:1", runetypes.ImagePullAlways, false)
	assert.ErrorContains(t, err, `unauthorized: deployer with "***", sent ***`)
	assert.ErrorContains(t, err, `registry pattern "ghcr.io" was rejected`)
}

package docker

import (
	"context"
	"encoding/json"
	"errors"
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

type failingBody struct{ err error }

func (b failingBody) Read([]byte) (int, error) { return 0, b.err }
func (failingBody) Close() error               { return nil }

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The answer can also fail after Docker accepted the pull.
func TestPullImage_HidesTheLoginInTheStream(t *testing.T) {
	cli, err := client.NewClientWithOpts(client.WithVersion("1.41"), client.WithHTTPClient(&http.Client{
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{},
				Body: failingBody{errors.New(`unauthorized: "hunter2&value"`)}}, nil
		}),
	}))
	require.NoError(t, err)
	auth := newAuthTestRunner(t, RegistryConfig{Registry: "ghcr.io", Auth: RegistryAuth{Type: "basic", Username: "deployer", Password: "hunter2&value"}})
	r := &DockerRunner{client: cli, logger: log.NewTestLogger(), config: auth.config, auth: auth}

	err = r.pullImage(context.Background(), "ghcr.io/org/app:1", runetypes.ImagePullAlways, false)
	assert.ErrorContains(t, err, `unauthorized: "***" (the credential`)
}

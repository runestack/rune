package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runed can start before Docker does, as after a reboot, and must not stay on
// an API version that Docker is too old for.
func TestClient_NegotiatesOnceDockerAnswers(t *testing.T) {
	up := false
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case !up:
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.HasSuffix(req.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.43")
		default:
			asked = append(asked, req.URL.Path)
			_, _ = w.Write([]byte("[]"))
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_API_VERSION", "")
	r, err := NewDockerRunnerWithConfig(log.NewTestLogger(), DefaultDockerConfig())
	require.NoError(t, err)
	_, err = r.List(context.Background(), "")
	require.Error(t, err)

	up = true
	_, err = r.List(context.Background(), "")
	require.NoError(t, err)
	assert.Equal(t, []string{"/v1.43/containers/json"}, asked)
}

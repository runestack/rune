package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	runetypes "github.com/runestack/rune/pkg/types"
)

func TestExitCode(t *testing.T) {
	for name, tc := range map[string]struct {
		state  *container.State // nil: no such container
		down   bool
		ended  bool
		code   int
		gone   bool
		failed bool
	}{
		"failed":         {state: &container.State{Status: container.StateExited, ExitCode: 3}, ended: true, code: 3},
		"ended":          {state: &container.State{Status: container.StateExited}, ended: true},
		"dead":           {state: &container.State{Status: container.StateDead, ExitCode: 137}, ended: true, code: 137},
		"running":        {state: &container.State{Status: container.StateRunning, Running: true}},
		"never started":  {state: &container.State{Status: container.StateCreated}},
		"removed":        {gone: true, failed: true},
		"Docker is down": {down: true, failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case tc.down:
					w.WriteHeader(http.StatusServiceUnavailable)
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					_, _ = w.Write([]byte("[]"))
				case tc.state == nil:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"No such container"}`))
				default:
					_ = json.NewEncoder(w).Encode(container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{ID: "c", State: tc.state}})
				}
			}))
			defer srv.Close()
			cli, err := client.NewClientWithOpts(client.WithHost("tcp://" + srv.Listener.Addr().String()))
			require.NoError(t, err)
			r := &DockerRunner{client: cli, logger: log.NewTestLogger()}

			code, ended, err := r.ExitCode(context.Background(), &runetypes.Instance{ID: "i", ContainerID: "c"})
			assert.Equal(t, tc.failed, err != nil, "%v", err)
			assert.Equal(t, tc.gone, errdefs.IsNotFound(err), "%v", err)
			assert.Equal(t, tc.ended, ended)
			assert.Equal(t, tc.code, code)
		})
	}
}

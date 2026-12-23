package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/runestack/rune/pkg/log"
	runetypes "github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dnsRunner is a runner whose daemon has one container, c1, created with
// host. inspects counts how often it was asked about it.
func dnsRunner(t *testing.T, host *container.HostConfig) (r *DockerRunner, inspects *int) {
	t.Helper()
	inspects = new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !strings.HasSuffix(req.URL.Path, "/containers/c1/json") {
			http.NotFound(w, req)
			return
		}
		*inspects++
		_ = json.NewEncoder(w).Encode(container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{ID: "c1", HostConfig: host},
		})
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.41"))
	require.NoError(t, err)
	cfg := DefaultDockerConfig()
	return &DockerRunner{client: c, logger: log.NewTestLogger(), config: cfg, mounts: newMountMaterializer(cfg)}, inspects
}

func TestStaleSettings_DNS(t *testing.T) {
	ours := []string{"172.17.0.1", "172.18.0.1"}
	for _, tc := range []struct {
		name      string
		injecting []string
		container []string
		stale     bool
	}{
		{"created before DNS was wired", ours, nil, true},
		{"only an address Rune no longer serves", ours, []string{"172.30.0.1"}, true},
		{"one current address is enough", ours, []string{"172.30.0.1", "172.18.0.1"}, false},
		{"node injects no DNS", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := dnsRunner(t, &container.HostConfig{DNS: tc.container})
			r.SetDNSInjection(tc.injecting, []string{"rune."})
			reason, err := r.StaleSettings(context.Background(), &runetypes.Instance{ContainerID: "c1"})
			require.NoError(t, err)
			assert.Equal(t, tc.stale, reason != "", reason)
		})
	}
}

// A container this runner creates must pass its own check. If it did not,
// the orchestrator would replace it on every reconcile.
func TestStaleSettings_ANewContainerPasses(t *testing.T) {
	r, _ := dnsRunner(t, nil)
	r.SetDNSInjection([]string{"172.17.0.1"}, []string{"rune."})
	inst := &runetypes.Instance{ID: "i1", Name: "web-a", Namespace: "default", ServiceID: "svc", ServiceName: "web",
		Metadata: &runetypes.InstanceMetadata{Image: "app:v1"}}
	_, host, err := r.instanceToContainerConfig(inst)
	require.NoError(t, err)

	created, inspects := dnsRunner(t, host)
	created.SetDNSInjection([]string{"172.17.0.1"}, []string{"rune."})
	inst.ContainerID = "c1"
	for range 3 {
		reason, err := created.StaleSettings(context.Background(), inst)
		require.NoError(t, err)
		assert.Empty(t, reason)
	}
	assert.Equal(t, 1, *inspects, "a container's DNS cannot change, so one look is enough")
}

func TestStaleSettings_AFailedInspectIsNotStale(t *testing.T) {
	r, _ := dnsRunner(t, nil)
	r.SetDNSInjection([]string{"172.17.0.1"}, nil)
	reason, err := r.StaleSettings(context.Background(), &runetypes.Instance{ContainerID: "gone"})
	assert.Error(t, err)
	assert.Empty(t, reason)
}

// What was learned about a container holds only for these servers, and only
// while the container exists.
func TestStaleSettings_LooksAgain(t *testing.T) {
	ctx := context.Background()
	r, inspects := dnsRunner(t, &container.HostConfig{DNS: []string{"172.17.0.1"}})
	inst := &runetypes.Instance{ContainerID: "c1"}
	r.SetDNSInjection([]string{"172.17.0.1"}, nil)
	reason, err := r.StaleSettings(ctx, inst)
	require.NoError(t, err)
	require.Empty(t, reason)

	require.NoError(t, r.Remove(ctx, inst, true))
	_, err = r.StaleSettings(ctx, inst)
	require.NoError(t, err)
	assert.Equal(t, 2, *inspects)

	r.SetDNSInjection([]string{"172.30.0.1"}, nil)
	reason, err = r.StaleSettings(ctx, inst)
	require.NoError(t, err)
	assert.NotEmpty(t, reason)
}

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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
)

// A container without a name must not crash runed, and must not be hidden
// either: the reconciler has to see it to remove it.
func TestListContainersWithoutAName(t *testing.T) {
	labels := func(id string) map[string]string {
		return map[string]string{"rune.managed": "true", "rune.instance.id": id, "rune.namespace": "default", "rune.service.name": "web"}
	}
	containers := []container.Summary{
		{ID: "c0", State: "running", Labels: labels("i0"), Names: []string{"/default-web-0-i0"}},
		{ID: "c1", State: "dead", Labels: labels("i1")},
		{ID: "c2", State: "dead", Labels: labels("i2"), Names: []string{}},
		{ID: "c3", State: "created", Labels: labels("i3"), Names: []string{""}},
		{ID: "c4", State: "created", Labels: labels("i4"), Names: []string{"/"}},
		{ID: "c5", State: "dead", Labels: map[string]string{"rune.managed": "true"}},
	}
	var removed []string
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			removed = append(removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(containers)
	}))
	defer docker.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://" + docker.Listener.Addr().String()))
	require.NoError(t, err)
	r := &DockerRunner{client: cli, logger: log.NewTestLogger()}

	got, err := r.List(context.Background(), "")
	require.NoError(t, err)
	names := map[string]string{}
	for _, in := range got {
		names[in.ID] = in.Name
		assert.Equal(t, "web", in.ServiceName)
		require.NoError(t, r.Remove(context.Background(), in, true))
	}
	assert.Equal(t, map[string]string{"i0": "default-web-0-i0", "i1": "i1", "i2": "i2", "i3": "i3", "i4": "i4"}, names)
	assert.Equal(t, []string{"c0", "c1", "c2", "c3", "c4"}, removed)
}

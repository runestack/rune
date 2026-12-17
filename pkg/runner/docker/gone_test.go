package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	runetypes "github.com/runestack/rune/pkg/types"
)

// A container counts as gone only if Docker finds none for the instance, not
// if just the recorded ID is wrong: its volumes go to another one then.
func TestStopAndRemoveWhenTheContainerIsNotFound(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded string
		listed   []string
		known    string // what Docker finds by ID
		listFail bool
		gone, ok bool
	}{
		"removed already":                        {recorded: "old", gone: true},
		"never recorded, none there":             {gone: true},
		"recorded ID is stale":                   {recorded: "old", listed: []string{"live"}, known: "live", ok: true},
		"listed but not found":                   {recorded: "old", listed: []string{"old"}, gone: true},
		"listed under another ID, but not found": {recorded: "old", listed: []string{"live"}, gone: true},
		"can't be looked up":                     {recorded: "old", listFail: true},
	} {
		t.Run(name, func(t *testing.T) {
			var done []string
			docker := httptest.NewServer(fakeDocker(tc.listed, tc.known, tc.listFail, &done))
			defer docker.Close()
			cli, err := client.NewClientWithOpts(client.WithHost("tcp://" + docker.Listener.Addr().String()))
			require.NoError(t, err)
			r := &DockerRunner{client: cli, logger: log.NewTestLogger()}
			inst := &runetypes.Instance{ID: "i", Namespace: "default", ContainerID: tc.recorded}

			for _, err := range []error{r.Stop(context.Background(), inst, time.Second), r.Remove(context.Background(), inst, true)} {
				assert.Equal(t, tc.ok, err == nil)
				assert.Equal(t, tc.gone, errdefs.IsNotFound(err), "%v", err)
			}
			stopped := done
			_, err = r.Status(context.Background(), &runetypes.Instance{ID: "i", Namespace: "default", ContainerID: tc.recorded})
			assert.Equal(t, tc.gone, errdefs.IsNotFound(err), "%v", err)
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			_, err = r.Status(cancelled, inst)
			assert.False(t, err == nil || errdefs.IsNotFound(err), "%v", err)
			if tc.ok {
				assert.Equal(t, []string{"POST live", "DELETE live"}, stopped)
			}
		})
	}
}

// fakeDocker lists the containers listed, or fails to with listFail, and knows
// only the one called known. It adds what it did to done.
func fakeDocker(listed []string, known string, listFail bool, done *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			if listFail {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			list := []container.Summary{}
			for _, id := range listed {
				list = append(list, container.Summary{ID: id})
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		id := path.Base(strings.TrimSuffix(strings.TrimSuffix(r.URL.Path, "/stop"), "/json"))
		if id != known {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such container"}`))
			return
		}
		*done = append(*done, r.Method+" "+id)
		w.WriteHeader(http.StatusNoContent)
	}
}

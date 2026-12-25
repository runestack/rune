package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	runetypes "github.com/runestack/rune/pkg/types"
)

// After a pause, reads that start together each find their container's old
// sample. None may give the average over the pause instead of current use.
func TestInstanceStats_AfterAPause(t *testing.T) {
	var oneShots atomic.Int32
	// Each container uses 10% of the host now; over the pause it averaged
	// about 5%.
	docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/stats") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var sr container.StatsResponse
		sr.CPUStats.CPUUsage.TotalUsage, sr.CPUStats.SystemUsage = 51e9, 1010e9
		if r.URL.Query().Get("one-shot") != "" {
			oneShots.Add(1)
		} else {
			sr.PreCPUStats.CPUUsage.TotalUsage, sr.PreCPUStats.SystemUsage = 50e9, 1000e9
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sr)
	}))
	defer docker.Close()
	cli, err := client.NewClientWithOpts(client.WithHost("tcp://" + docker.Listener.Addr().String()))
	require.NoError(t, err)
	r := &DockerRunner{client: cli, logger: log.NewTestLogger(), stats: newStatsCache()}

	const n = 5
	paused := time.Now().Add(-statsSampleMaxAge - time.Minute)
	for i := range n {
		r.stats.m[fmt.Sprintf("c-%d", i)] = statSample{cpuTotal: 1e9, sysTotal: 100e9, taken: paused,
			lastUsage: &runetypes.InstanceUsage{CPUPercent: 5}}
	}
	var wg sync.WaitGroup
	usages := make([]*runetypes.InstanceUsage, n)
	for i := range n {
		wg.Go(func() {
			u, err := r.InstanceStats(context.Background(), &runetypes.Instance{ID: "i", ContainerID: fmt.Sprintf("c-%d", i)})
			assert.NoError(t, err)
			usages[i] = u
		})
	}
	wg.Wait()

	for i, u := range usages {
		require.NotNil(t, u, "c-%d", i)
		assert.InDelta(t, 10.0, u.CPUPercent, 0.01, "c-%d: averaged over the pause", i)
	}
	assert.Zero(t, oneShots.Load(), "a read computed against a sample from before the pause")
}

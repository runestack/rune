package dataplane

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

type recordingVIPHost struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (h *recordingVIPHost) record(call string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, call)
}
func (h *recordingVIPHost) holdRange() error { h.record("hold"); return h.err }
func (h *recordingVIPHost) add(net.IP) error { h.record("add"); return nil }
func (h *recordingVIPHost) remove(net.IP)    { h.record("remove") }

// A container can be dialing a service from before runed started. The service
// range has to be held by the time that service's VIP appears.
func TestStart_HoldsTheServiceRangeBeforeAnyVIP(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode Mode
		err  error
		want []string
	}{
		{"production", ModeProduction, nil, []string{"hold", "add"}},
		{"it fails", ModeProduction, errors.New("no"), []string{"hold", "add"}},
		{"dev mode has no VIPs", ModeDev, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewTestStore()
			svc := metricsService("id-a", "api", "prod", mustFreePort(t), 1, "127.0.0.0/8")
			svc.Discovery = &types.ServiceDiscovery{VIP: "127.0.0.1"}
			if err := st.Create(t.Context(), types.ResourceTypeService, svc.Namespace, svc.Name, svc); err != nil {
				t.Fatal(err)
			}
			dp, err := New(Config{OrderedLog: newTestOlog(t), Store: st, Mode: tc.mode, Node: StaticNodeID("nodeA")})
			if err != nil {
				t.Fatal(err)
			}
			host := &recordingVIPHost{err: tc.err}
			dp.vipHost = host
			if err := dp.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dp.Stop(context.Background()) }()
			host.mu.Lock()
			defer host.mu.Unlock()
			if !slices.Equal(host.calls, tc.want) {
				t.Errorf("got %v, want %v", host.calls, tc.want)
			}
		})
	}
}

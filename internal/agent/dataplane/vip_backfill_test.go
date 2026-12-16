package dataplane

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/vip"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

const backfillVIP = "10.96.0.10"

// oneVIP gives every service the same VIP and records releases.
type oneVIP struct {
	vip      string
	released []string
}

func (v *oneVIP) Allocate(context.Context, string) (net.IP, error) { return net.ParseIP(v.vip), nil }
func (v *oneVIP) Release(id string) error                          { v.released = append(v.released, id); return nil }

// failingUpdates fails every UpdateFunc.
type failingUpdates struct{ store.Store }

func (failingUpdates) UpdateFunc(context.Context, types.ResourceType, string, string, interface{}, func() error, ...store.UpdateOption) error {
	return errors.New("disk full")
}

// A cast stores a service without a VIP, and the dataplane fills it in from
// the Created event. By then the stored row can have moved on.
func TestVIPBackfill(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		// row edits the stored service after its Created event was sent;
		// nil deletes it.
		row          func(*types.Service)
		wrap         func(store.Store) store.Store
		wantVIP      string // on the stored row
		wantServing  bool
		wantReleased bool
	}{
		{
			name:    "stores only the VIP",
			row:     func(s *types.Service) { s.Scale = 3; s.Status = types.ServiceStatusRunning },
			wantVIP: backfillVIP, wantServing: true,
		},
		{
			name: "keeps other discovery settings",
			row: func(s *types.Service) {
				s.Discovery = &types.ServiceDiscovery{Mode: "headless"}
			},
			wantVIP: backfillVIP, wantServing: true,
		},
		{
			name:    "keeps a VIP already stored",
			row:     func(s *types.Service) { s.Discovery = &types.ServiceDiscovery{VIP: "10.96.0.99"} },
			wantVIP: "10.96.0.99", wantServing: true,
		},
		{
			name: "being deleted",
			row: func(s *types.Service) {
				s.Status = types.ServiceStatusDeleted
				s.Metadata = &types.ServiceMetadata{
					DeletionTimestamp: &now,
					Finalizers:        []types.FinalizerType{types.FinalizerTypeInstanceCleanup},
				}
			},
			wantReleased: true,
		},
		{
			// A rollback can undo the delete, and the service keeps its VIP.
			name: "being deleted with a VIP stored",
			row: func(s *types.Service) {
				s.Status = types.ServiceStatusDeleted
				s.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now}
				s.Discovery = &types.ServiceDiscovery{VIP: backfillVIP}
			},
			wantVIP: backfillVIP,
		},
		{
			name:         "replaced by another of the same name",
			row:          func(s *types.Service) { s.ID = "id-new" },
			wantReleased: true,
		},
		{name: "gone", wantReleased: true},
		{
			name:        "keeps serving when the store fails",
			row:         func(*types.Service) {},
			wrap:        func(st store.Store) store.Store { return failingUpdates{st} },
			wantServing: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			event := metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
			event.Discovery = &types.ServiceDiscovery{}

			st := store.NewBadgerStore(log.NewTestLogger())
			require.NoError(t, st.Open(t.TempDir()))
			t.Cleanup(func() { _ = st.Close() })
			var want types.Service
			if tc.row != nil {
				want = *event
				want.Discovery = &types.ServiceDiscovery{}
				tc.row(&want)
				require.NoError(t, st.Create(ctx, types.ResourceTypeService, "prod", "api", &want))
			}
			var dpStore store.Store = st
			if tc.wrap != nil {
				dpStore = tc.wrap(st)
			}
			vips := &oneVIP{vip: backfillVIP}
			// Not started, so this test's event is the only one it handles.
			dp, err := New(Config{
				OrderedLog: newTestOlog(t), Store: dpStore, Mode: ModeDev, Node: StaticNodeID("nodeA"),
				VIPResolver: vips,
			})
			require.NoError(t, err)
			t.Cleanup(func() { dp.proxy.Shutdown(ctx) })

			dp.handleServiceWatchEvent(ctx, store.WatchEvent{Type: store.WatchEventCreated, Resource: event})

			var row types.Service
			err = st.Get(ctx, types.ResourceTypeService, "prod", "api", &row)
			if tc.row == nil {
				assert.ErrorIs(t, err, store.ErrNotFound, "the deleted service came back")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantVIP, row.Discovery.VIP)
				want.Discovery.VIP, row.Discovery.VIP = "", ""
				assert.Equal(t, want.ID, row.ID)
				assert.Equal(t, want.Status, row.Status)
				assert.Equal(t, want.Scale, row.Scale)
				assert.Equal(t, want.Discovery, row.Discovery)
				if want.Metadata != nil {
					require.NotNil(t, row.Metadata)
					assert.NotNil(t, row.Metadata.DeletionTimestamp, "the delete was undone")
					assert.Equal(t, want.Metadata.Finalizers, row.Metadata.Finalizers)
				}
			}
			_, serving := dp.svcRegistered["id-a"]
			assert.Equal(t, tc.wantServing, serving, "registered")
			assert.Equal(t, tc.wantServing, len(dp.proxy.Snapshot()) == 1, "listening")
			if tc.wantReleased {
				assert.Equal(t, []string{"id-a"}, vips.released)
			} else {
				assert.Empty(t, vips.released)
			}
			assert.Empty(t, event.Discovery.VIP, "the event's service is shared, so it must not change")
		})
	}
}

// A delete can be undone after its service's VIP was nearly given back. The
// service keeps the VIP, and no one else is given it.
func TestVIPBackfill_UndoneDeleteKeepsItsVIP(t *testing.T) {
	cooldown := vip.ReleaseCooldown
	vip.ReleaseCooldown = time.Millisecond
	t.Cleanup(func() { vip.ReleaseCooldown = cooldown })

	for name, stored := range map[string]bool{"VIP stored before the delete": true, "VIP never stored": false} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			olog := newTestOlog(t)
			vips, err := vip.New(olog, vip.Options{CIDR: "10.96.0.0/24", SkipRouteCheck: true})
			require.NoError(t, err)
			require.NoError(t, vips.Bootstrap(ctx))
			t.Cleanup(func() { _ = vips.Close() })
			st := store.NewTestStore()
			dp, err := New(Config{OrderedLog: olog, Store: st, Mode: ModeDev, Node: StaticNodeID("nodeA"), VIPResolver: vips})
			require.NoError(t, err)
			t.Cleanup(func() { dp.proxy.Shutdown(ctx) })
			update := func(svc types.Service) {
				dp.handleServiceWatchEvent(ctx, store.WatchEvent{Type: store.WatchEventUpdated, Resource: &svc})
			}

			created := *metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
			created.Discovery = nil
			require.NoError(t, st.Create(ctx, types.ResourceTypeService, "prod", "api", &created))
			if stored {
				update(created)
			}
			var live types.Service
			require.NoError(t, st.Get(ctx, types.ResourceTypeService, "prod", "api", &live))
			now := time.Now()
			deleted := live
			deleted.Status = types.ServiceStatusDeleted
			deleted.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now}
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "prod", "api", &deleted))
			update(created) // sent before the VIP was stored
			update(deleted)
			require.NoError(t, st.Update(ctx, types.ResourceTypeService, "prod", "api", &live))
			update(live)

			require.NoError(t, st.Get(ctx, types.ResourceTypeService, "prod", "api", &live))
			time.Sleep(1500 * time.Millisecond) // the release worker runs every second
			other, err := vips.Allocate(ctx, "id-b")
			require.NoError(t, err)
			assert.NotEqual(t, live.Discovery.VIP, other.String(), "two services hold one VIP")
		})
	}
}

// A released VIP goes to another service. Nothing of the old one may still
// answer on it.
func TestVIPBackfill_ReusedVIPServesOnlyItsNewService(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	failing := &struct{ store.Store }{failingUpdates{st}}
	dp, err := New(Config{
		OrderedLog: newTestOlog(t), Store: failing, Mode: ModeDev, Node: StaticNodeID("nodeA"),
		VIPResolver: &oneVIP{vip: "127.0.0.1"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { dp.proxy.Shutdown(ctx) })

	// The old service serves without its VIP stored, then is deleted.
	old := metricsService("id-old", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
	old.Discovery = nil
	send := func(svc *types.Service) {
		dp.handleServiceWatchEvent(ctx, store.WatchEvent{Type: store.WatchEventUpdated, Resource: svc})
	}
	send(old)
	require.Equal(t, 1, openListeners(dp)["id-old"])
	failing.Store = st
	send(old)
	require.Equal(t, []string{"id-old"}, dp.cfg.VIPResolver.(*oneVIP).released)
	assert.Nil(t, dp.PolicyFor("id-old"))

	next := metricsService("id-new", "web", "prod", old.Ports[0].Port, 5678, "127.0.0.0/8")
	next.Discovery = nil
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "prod", "web", next))
	send(next)
	listeners := dp.proxy.Snapshot()
	require.Len(t, listeners, 1)
	assert.Equal(t, "id-new", listeners[0].ServiceID)
	assert.Equal(t, 5678, listeners[0].TargetPort)
}

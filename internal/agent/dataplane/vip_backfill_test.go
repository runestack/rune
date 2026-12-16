package dataplane

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

const backfillVIP = "10.96.0.10"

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

			st := store.NewTestStore()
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
			var released []string
			// Not started, so this test's event is the only one it handles.
			dp, err := New(Config{
				OrderedLog: newTestOlog(t), Store: dpStore, Mode: ModeDev, Node: StaticNodeID("nodeA"),
				VIPResolver: FuncVIPResolver{
					Fn:      func(context.Context, string) (net.IP, error) { return net.ParseIP(backfillVIP), nil },
					Release: func(id string) error { released = append(released, id); return nil },
				},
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
				assert.Equal(t, []string{"id-a"}, released)
			} else {
				assert.Empty(t, released)
			}
			assert.Empty(t, event.Discovery.VIP, "the event's service is shared, so it must not change")
		})
	}
}

package dataplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// failingReads fails every Get.
type failingReads struct{ store.Store }

func (failingReads) Get(context.Context, types.ResourceType, string, string, interface{}) error {
	return errors.New("disk error")
}

// An update's event can arrive after later changes to the service. What is
// stored decides what the dataplane serves, not the event.
func TestServiceUpdateEvent_ArrivingLate(t *testing.T) {
	now := time.Now()
	const updated = 5678
	for _, tc := range []struct {
		name string
		// row edits the stored service after the event was sent; nil deletes it.
		row        func(*types.Service)
		readsFail  bool
		wantTarget int // 0 if the service must not be served
	}{
		{name: "the service is gone"},
		{name: "the service is being deleted", row: func(s *types.Service) {
			s.Status = types.ServiceStatusDeleted
			s.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now}
		}},
		{name: "another service took its name", row: func(s *types.Service) { s.ID = "id-new" }},
		{name: "the service has changed since", row: func(s *types.Service) {
			s.Ports = []types.ServicePort{{Name: "http", Port: s.Ports[0].Port, TargetPort: updated}}
		}, wantTarget: updated},
		{name: "the store can't be read", row: func(*types.Service) {}, readsFail: true, wantTarget: 1234},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			event := metricsService("id-a", "api", "prod", mustFreePort(t), 1234, "127.0.0.0/8")
			st := store.NewTestStore()
			if tc.row != nil {
				row := *event
				tc.row(&row)
				require.NoError(t, st.Create(ctx, types.ResourceTypeService, "prod", "api", &row))
			}
			var dpStore store.Store = st
			if tc.readsFail {
				dpStore = failingReads{st}
			}
			dp, err := New(Config{OrderedLog: newTestOlog(t), Store: dpStore, Mode: ModeDev, Node: StaticNodeID("nodeA")})
			require.NoError(t, err)
			t.Cleanup(func() { dp.proxy.Shutdown(ctx) })

			dp.handleServiceWatchEvent(ctx, store.WatchEvent{Type: store.WatchEventUpdated, Resource: event})

			listeners := dp.proxy.Snapshot()
			if tc.wantTarget == 0 {
				assert.Empty(t, listeners)
				assert.Nil(t, dp.PolicyFor("id-a"))
				wantNoAPIGauges(t, scrape(t, dp))
				return
			}
			require.Len(t, listeners, 1)
			assert.Equal(t, tc.wantTarget, listeners[0].TargetPort)
			assert.NotNil(t, dp.PolicyFor("id-a"))
		})
	}
}

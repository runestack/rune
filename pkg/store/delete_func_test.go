package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

func deleteFuncStores(t *testing.T) map[string]Store {
	t.Helper()
	badger, _, cleanup := setupTestStore(t)
	t.Cleanup(cleanup)
	memory, test := NewMemoryStore(), NewTestStore()
	require.NoError(t, memory.Open(t.TempDir()))
	t.Cleanup(func() { _ = memory.Close() })
	require.NoError(t, test.Open(t.TempDir()))
	t.Cleanup(func() { _ = test.Close() })
	return map[string]Store{"badger": badger, "memory": memory, "test": test}
}

func seedService(t *testing.T, s Store, name string, scale int) {
	t.Helper()
	require.NoError(t, s.Create(context.Background(), types.ResourceTypeService, "ns", name,
		&types.Service{Name: name, Namespace: "ns", Scale: scale}))
}

func exists(t *testing.T, s Store, name string) bool {
	t.Helper()
	var got types.Service
	err := s.Get(context.Background(), types.ResourceTypeService, "ns", name, &got)
	if err != nil && !IsNotFoundError(err) {
		t.Fatal(err)
	}
	return err == nil
}

// watchDeletes collects the Deleted events s emits for services in ns;
// call the returned func once the deletes are done.
func watchDeletes(t *testing.T, s Store) func() map[string][]WatchEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events, err := s.Watch(ctx, types.ResourceTypeService, "ns")
	require.NoError(t, err)
	return func() map[string][]WatchEvent {
		deleted := map[string][]WatchEvent{}
		for {
			select {
			case ev := <-events:
				if ev.Type == WatchEventDeleted {
					deleted[ev.Name] = append(deleted[ev.Name], ev)
				}
			case <-time.After(300 * time.Millisecond):
				return deleted
			}
		}
	}
}

// A refused or skipped delete keeps the record and emits no Deleted event:
// a watcher would act on storage that still exists.
func TestDeleteFunc_CheckRefuses(t *testing.T) {
	refused := errors.New("refused")
	for name, s := range deleteFuncStores(t) {
		t.Run(name, func(t *testing.T) {
			deletes := watchDeletes(t, s)
			seedService(t, s, "svc", 3)
			var got types.Service
			err := s.DeleteFunc(context.Background(), types.ResourceTypeService, "ns", "svc", &got, func() error {
				return refused
			})
			assert.ErrorIs(t, err, refused)
			assert.True(t, exists(t, s, "svc"), "a refused delete keeps the record")

			err = s.DeleteFunc(context.Background(), types.ResourceTypeService, "ns", "svc", &got, func() error {
				return ErrSkipUpdate
			})
			assert.NoError(t, err)
			assert.True(t, exists(t, s, "svc"), "a skipped delete keeps the record")
			assert.Empty(t, deletes()["svc"], "a kept record emits no Deleted event")
		})
	}
}

func TestDeleteFunc_CheckPasses(t *testing.T) {
	for name, s := range deleteFuncStores(t) {
		t.Run(name, func(t *testing.T) {
			seedService(t, s, "svc", 3)
			got := types.Service{Image: "left-over"}
			var seen types.Service
			err := s.DeleteFunc(context.Background(), types.ResourceTypeService, "ns", "svc", &got, func() error {
				seen = got
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, 3, seen.Scale, "check sees the record as stored")
			assert.Empty(t, seen.Image, "the target is replaced, not merged into")
			assert.False(t, exists(t, s, "svc"))
		})
	}
}

func TestDeleteFunc_NotFound(t *testing.T) {
	for name, s := range deleteFuncStores(t) {
		t.Run(name, func(t *testing.T) {
			seedService(t, s, "other", 1) // so the namespace exists
			var got types.Service
			ran := false
			err := s.DeleteFunc(context.Background(), types.ResourceTypeService, "ns", "missing", &got, func() error {
				ran = true
				return nil
			})
			assert.True(t, IsNotFoundError(err), "got %v", err)
			assert.False(t, ran)
		})
	}
}

// DeleteFunc emits what Delete emits for the same record: one Deleted event
// carrying the deleted object, or none on a store that emits no events.
func TestDeleteFunc_EmitsWhatDeleteEmits(t *testing.T) {
	for name, s := range deleteFuncStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			deletes := watchDeletes(t, s)
			seedService(t, s, "plain", 4)
			seedService(t, s, "checked", 4)
			seedService(t, s, "sourced", 4)

			require.NoError(t, s.Delete(ctx, types.ResourceTypeService, "ns", "plain"))
			var got types.Service
			require.NoError(t, s.DeleteFunc(ctx, types.ResourceTypeService, "ns", "checked", &got, func() error { return nil }))
			require.NoError(t, s.DeleteFunc(ctx, types.ResourceTypeService, "ns", "sourced", &got, func() error { return nil },
				WithSource(EventSourceAPI)))

			deleted := deletes()
			require.Len(t, deleted["sourced"], len(deleted["plain"]))
			for _, ev := range deleted["sourced"] {
				assert.Equal(t, EventSourceAPI, ev.Source, "the event carries WithSource's source")
			}
			if name != "memory" { // MemoryStore emits no events
				require.Len(t, deleted["plain"], 1)
			}
			require.Len(t, deleted["checked"], len(deleted["plain"]))
			for i, ev := range deleted["checked"] {
				want := deleted["plain"][i]
				assert.Equal(t, fmt.Sprintf("%T", want.Resource), fmt.Sprintf("%T", ev.Resource))
				assert.Equal(t, want.Source, ev.Source)
				b, err := json.Marshal(ev.Resource)
				require.NoError(t, err)
				var deletedSvc types.Service
				require.NoError(t, json.Unmarshal(b, &deletedSvc))
				assert.Equal(t, "checked", deletedSvc.Name)
				assert.Equal(t, 4, deletedSvc.Scale)
			}
		})
	}
}

// A write between DeleteFunc's read and its delete makes it read and check
// again; it never deletes a record its check did not see.
func TestDeleteFunc_BadgerRetriesTheCheckOnConflict(t *testing.T) {
	s, _, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()
	deletes := watchDeletes(t, s)
	seedService(t, s, "svc", 1)

	var got types.Service
	var scales []int
	err := s.DeleteFunc(ctx, types.ResourceTypeService, "ns", "svc", &got, func() error {
		scales = append(scales, got.Scale)
		if len(scales) == 1 {
			require.NoError(t, s.Update(ctx, types.ResourceTypeService, "ns", "svc",
				&types.Service{Name: "svc", Namespace: "ns", Scale: 7}))
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []int{1, 7}, scales, "the check runs again on the record as rewritten")
	assert.False(t, exists(t, s, "svc"))

	// A check that refuses the rewritten record keeps it.
	seedService(t, s, "kept", 1)
	calls := 0
	err = s.DeleteFunc(ctx, types.ResourceTypeService, "ns", "kept", &got, func() error {
		calls++
		if calls == 1 {
			require.NoError(t, s.Update(ctx, types.ResourceTypeService, "ns", "kept",
				&types.Service{Name: "kept", Namespace: "ns", Scale: 7}))
			return nil
		}
		if got.Scale != 1 {
			return errors.New("changed")
		}
		return nil
	})
	assert.EqualError(t, err, "changed")
	assert.True(t, exists(t, s, "kept"))

	deleted := deletes()
	assert.Len(t, deleted["svc"], 1, "one event for the delete, none for the conflicted attempt")
	assert.Empty(t, deleted["kept"], "a kept record emits no Deleted event")
}

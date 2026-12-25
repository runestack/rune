package events

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openDB(t *testing.T) *badger.DB {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// reopen is a recorder of a new run on the same database.
func reopen(t *testing.T, db *badger.DB, opts Options) *Recorder {
	t.Helper()
	r, err := NewRecorder(db, log.NewTestLogger(), opts)
	require.NoError(t, err)
	return r
}

func listSeqs(t *testing.T, r *Recorder, ns, kind, name string) []int64 {
	t.Helper()
	evs, err := r.ListByResource(context.Background(), ns, kind, name, 0)
	require.NoError(t, err)
	return seqsOf(evs)
}

// The events of an earlier run stay listed next to new ones, whether the new
// run lists or emits first.
func TestRecorder_KeepsStoredEventsAfterRestart(t *testing.T) {
	ctx := context.Background()
	for _, listFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("listFirst=%v", listFirst), func(t *testing.T) {
			db := openDB(t)
			r1 := reopen(t, db, Options{})
			require.NoError(t, r1.Emit(ctx, mkEvent("A", "1")))
			require.NoError(t, r1.Emit(ctx, mkEvent("B", "2")))

			r2 := reopen(t, db, Options{})
			if listFirst {
				assert.Equal(t, []int64{2, 1}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
			}
			require.NoError(t, r2.Emit(ctx, mkEvent("C", "3")))
			assert.Equal(t, []int64{3, 2, 1}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
		})
	}
}

// A repeat of the last event before the restart folds into it, and the keys
// of the old one go.
func TestRecorder_FoldsARepeatAfterRestart(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{})
	require.NoError(t, r1.Emit(ctx, mkEvent("BackOff", "x")))
	before, err := r1.ListByResource(ctx, "shared", "Instance", "flo-0", 0)
	require.NoError(t, err)

	r2 := reopen(t, db, Options{})
	require.NoError(t, r2.Emit(ctx, mkEvent("BackOff", "x")))
	got, err := r2.ListByResource(ctx, "shared", "Instance", "flo-0", 0)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 2, got[0].Count)
	assert.Equal(t, int64(2), got[0].Seq)
	assert.Equal(t, before[0].ID, got[0].ID)
	assert.True(t, before[0].FirstSeen.Equal(got[0].FirstSeen))

	all, _, err := r2.ListSince(ctx, "", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, seqsOf(all), "the old by-seq key is gone")
	forgetRings(r2)
	assert.Equal(t, []int64{2}, listSeqs(t, r2, "shared", "Instance", "flo-0"), "the old by-resource key is gone")
}

// The ring keeps its cap, and events that expired don't come back.
func TestRecorder_LoadsWithinCapAndTTL(t *testing.T) {
	ctx := context.Background()
	t.Run("cap", func(t *testing.T) {
		db := openDB(t)
		r1 := reopen(t, db, Options{RingPerKey: 3})
		for i := range 5 {
			require.NoError(t, r1.Emit(ctx, mkEvent("R", fmt.Sprint(i))))
		}
		r2 := reopen(t, db, Options{RingPerKey: 3})
		require.NoError(t, r2.Emit(ctx, mkEvent("R", "new")))
		assert.Equal(t, []int64{6, 5, 4}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
	})
	t.Run("ttl", func(t *testing.T) {
		db := openDB(t)
		r1 := reopen(t, db, Options{TTL: time.Second})
		require.NoError(t, r1.Emit(ctx, mkEvent("A", "1")))
		time.Sleep(2 * time.Second) // Badger expires by the second
		r2 := reopen(t, db, Options{})
		require.NoError(t, r2.Emit(ctx, mkEvent("B", "2")))
		assert.Equal(t, []int64{2}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
	})
}

// A failed read neither fails nor loses an emit, and fails a list rather than
// passing off the ring as everything. The next read that works fills in,
// keeping an event the full disk refused meanwhile, within the cap.
func TestRecorder_FailedStoredRead(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{RingPerKey: 3})
	require.NoError(t, r1.Emit(ctx, mkEvent("A", "1")))
	require.NoError(t, r1.Emit(ctx, mkEvent("B", "2")))

	full := false
	r2 := reopen(t, db, Options{RingPerKey: 3, CheckWrite: func() error {
		if full {
			return errors.New("full")
		}
		return nil
	}})
	broken := errors.New("broken")
	r2.readStored = func(cacheKey, int) ([]types.Event, error) { return nil, broken }
	full = true
	require.NoError(t, r2.Emit(ctx, mkEvent("C", "3")))
	full = false
	require.NoError(t, r2.Emit(ctx, mkEvent("D", "4")))
	_, err := r2.ListByResource(ctx, "shared", "Instance", "flo-0", 0)
	require.ErrorIs(t, err, broken)

	r2.readStored = r2.storedEvents
	assert.Equal(t, []int64{4, 3, 2}, listSeqs(t, r2, "shared", "Instance", "flo-0"), "each once")
	assert.Len(t, r2.cache[cacheKey{"shared", "Instance", "flo-0"}], 3)
	forgetRings(r2)
	assert.Equal(t, []int64{4, 2, 1}, listSeqs(t, r2, "shared", "Instance", "flo-0"), "D was stored, C was not")
}

// A resource's store is read once, and a name without events leaves nothing.
func TestRecorder_ReadsStoredEventsOnce(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{})
	require.NoError(t, r1.Emit(ctx, mkEvent("A", "1")))

	r2 := reopen(t, db, Options{})
	reads := 0
	r2.readStored = func(ck cacheKey, limit int) ([]types.Event, error) {
		reads++
		return r2.storedEvents(ck, limit)
	}
	listSeqs(t, r2, "shared", "Instance", "flo-0")
	require.NoError(t, r2.Emit(ctx, mkEvent("B", "2")))
	listSeqs(t, r2, "shared", "Instance", "flo-0")
	assert.Equal(t, 1, reads)

	other := types.Event{Namespace: "shared", Kind: "Instance", Name: "flo-1"}
	other.Reason = "R1"
	require.NoError(t, r2.Emit(ctx, other))
	other.Reason = "R2"
	require.NoError(t, r2.Emit(ctx, other))
	assert.Equal(t, []int64{4, 3}, listSeqs(t, r2, "shared", "Instance", "flo-1"))
	assert.Equal(t, 2, reads, "a new resource is read once, at its first emit")

	assert.Empty(t, listSeqs(t, r2, "shared", "Instance", "nope"))
	assert.Len(t, r2.cache, 2)
	assert.Len(t, r2.loaded, 2)
}

// An event the full disk refused is still listed after the store is read.
func TestRecorder_KeepsARefusedEventWhenLoading(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{})
	require.NoError(t, r1.Emit(ctx, mkEvent("A", "1")))

	full := false
	r2 := reopen(t, db, Options{CheckWrite: func() error {
		if full {
			return errors.New("full")
		}
		return nil
	}})
	full = true
	require.NoError(t, r2.Emit(ctx, mkEvent("B", "2")))
	full = false
	require.NoError(t, r2.Emit(ctx, mkEvent("C", "3")))
	assert.Equal(t, []int64{3, 2, 1}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
}

// A name that starts another one, or a namespace that is empty, gets only its
// own events.
func TestRecorder_LoadsOnlyItsOwnResource(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{})
	emit := func(ns, kind, name string) {
		require.NoError(t, r1.Emit(ctx, types.Event{Namespace: ns, Kind: kind, Name: name, Reason: "R", Message: ns + kind + name}))
	}
	emit("shared", "Instance", "web")   // 1
	emit("shared", "Instance", "web/x") // 2
	emit("shared", "Instance", "web-1") // 3
	emit("", "Node", "n1")              // 4
	emit("default", "Node", "n1")       // 5
	emit("", "Node", "n1/x")            // 6

	r2 := reopen(t, db, Options{})
	assert.Equal(t, []int64{1}, listSeqs(t, r2, "shared", "Instance", "web"))
	assert.Equal(t, []int64{2}, listSeqs(t, r2, "shared", "Instance", "web/x"))
	assert.Equal(t, []int64{4}, listSeqs(t, r2, "", "Node", "n1"))
	assert.Equal(t, []int64{5}, listSeqs(t, r2, "default", "Node", "n1"))
}

// Emits and lists of many resources at once, on a new run.
func TestRecorder_LoadsConcurrently(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{})
	for i := range 20 {
		require.NoError(t, r1.Emit(ctx, types.Event{Namespace: "ns", Kind: "Instance", Name: fmt.Sprint(i), Reason: "old"}))
	}

	r2 := reopen(t, db, Options{})
	var wg sync.WaitGroup
	for i := range 20 {
		name := fmt.Sprint(i)
		wg.Add(2)
		go func() {
			defer wg.Done()
			assert.NoError(t, r2.Emit(ctx, types.Event{Namespace: "ns", Kind: "Instance", Name: name, Reason: "new"}))
		}()
		go func() {
			defer wg.Done()
			_, err := r2.ListByResource(ctx, "ns", "Instance", name, 0)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	for i := range 20 {
		evs, err := r2.ListByResource(ctx, "ns", "Instance", fmt.Sprint(i), 0)
		require.NoError(t, err)
		require.Len(t, evs, 2)
		assert.Equal(t, "new", evs[0].Reason)
		assert.Equal(t, "old", evs[1].Reason)
	}
}

// A stored event that doesn't decode is skipped, not a failure of every read.
func TestRecorder_SkipsAStoredEventThatDoesNotDecode(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	r1 := reopen(t, db, Options{})
	require.NoError(t, r1.Emit(ctx, mkEvent("A", "1")))
	require.NoError(t, db.Update(func(txn *badger.Txn) error {
		return txn.Set(resourceKey("shared", "Instance", "flo-0", 99), []byte("{"))
	}))

	r2 := reopen(t, db, Options{})
	assert.Equal(t, []int64{1}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
	require.NoError(t, r2.Emit(ctx, mkEvent("B", "2")))
	assert.Equal(t, []int64{2, 1}, listSeqs(t, r2, "shared", "Instance", "flo-0"))
}

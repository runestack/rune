package events

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRecorder(t *testing.T) *Recorder {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	r, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	return r
}

// forgetRings drops what the recorder holds in memory, as a restart does.
func forgetRings(r *Recorder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cache, r.loaded = map[cacheKey][]types.Event{}, map[cacheKey]bool{}
}

func mkEvent(reason, msg string) types.Event {
	return types.Event{
		Namespace: "shared", Kind: "Instance", Name: "flo-0",
		UID: "i-1", Level: types.EventLevelError, Reason: reason, Message: msg,
	}
}

func TestRecorder_EmitAssignsSeqAndID(t *testing.T) {
	r := newTestRecorder(t)
	ctx := context.Background()

	require.NoError(t, r.Emit(ctx, mkEvent("VolumeNotReady", "volume not ready")))
	got, err := r.ListByResource(ctx, "shared", "Instance", "flo-0", 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, int64(1), got[0].Seq)
	assert.Equal(t, "Instance/flo-0/1", got[0].ID)
	assert.Equal(t, 1, got[0].Count)
	assert.False(t, got[0].FirstSeen.IsZero())
	assert.False(t, got[0].LastSeen.IsZero())
}

// Identical consecutive events fold into one record, which moves to the end of
// the log, so that a reader who has already seen it gets it again.
func TestRecorder_Fold(t *testing.T) {
	r := newTestRecorder(t)
	ctx := context.Background()

	require.NoError(t, r.Emit(ctx, mkEvent("VolumeNotReady", "stalled")))
	first, cursor, err := r.ListSince(ctx, "", 0, 10)
	require.NoError(t, err)
	require.Len(t, first, 1)
	emitN(t, r, "other", 1)
	require.NoError(t, r.Emit(ctx, mkEvent("VolumeNotReady", "stalled")))
	milder := mkEvent("VolumeNotReady", "stalled")
	milder.Level = types.EventLevelWarn
	require.NoError(t, r.Emit(ctx, milder))

	again, last, err := r.ListSince(ctx, "shared", cursor, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{4}, seqsOf(again))
	assert.Equal(t, int64(4), last)
	assert.Equal(t, first[0].ID, again[0].ID)
	assert.True(t, first[0].FirstSeen.Equal(again[0].FirstSeen))
	all, _, err := r.ListLatest(ctx, "", 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{4, 2}, seqsOf(all))
	forgetRings(r) // read it from the store
	stored, err := r.ListByResource(ctx, "shared", "Instance", "flo-0", 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{4}, seqsOf(stored))

	got, err := r.ListByResource(ctx, "shared", "Instance", "flo-0", 10)
	require.NoError(t, err)
	require.Len(t, got, 1, "three identical events fold into one")
	assert.Equal(t, 3, got[0].Count)
	assert.Equal(t, int64(4), got[0].Seq)
	assert.Equal(t, types.EventLevelWarn, got[0].Level, "from the last one")
}

// A change in Reason breaks the fold.
func TestRecorder_FoldBreaksOnReason(t *testing.T) {
	r := newTestRecorder(t)
	ctx := context.Background()

	require.NoError(t, r.Emit(ctx, mkEvent("VolumeNotReady", "x")))
	require.NoError(t, r.Emit(ctx, mkEvent("SecretNotFound", "x")))

	got, err := r.ListByResource(ctx, "shared", "Instance", "flo-0", 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	// Newest first.
	assert.Equal(t, "SecretNotFound", got[0].Reason)
	assert.Equal(t, "VolumeNotReady", got[1].Reason)
	assert.Equal(t, int64(2), got[0].Seq)
	assert.Equal(t, int64(1), got[1].Seq)
}

// UID flip prevents folding across incarnations of the same name.
func TestRecorder_FoldBreaksOnUID(t *testing.T) {
	r := newTestRecorder(t)
	ctx := context.Background()

	e1 := mkEvent("CreateFailed", "boom")
	e1.UID = "old-uid"
	e2 := mkEvent("CreateFailed", "boom")
	e2.UID = "new-uid"

	require.NoError(t, r.Emit(ctx, e1))
	require.NoError(t, r.Emit(ctx, e2))

	got, err := r.ListByResource(ctx, "shared", "Instance", "flo-0", 10)
	require.NoError(t, err)
	assert.Len(t, got, 2, "different UIDs do not fold")
}

func emitN(t *testing.T, r *Recorder, namespace string, n int) {
	t.Helper()
	for i := range n {
		e := mkEvent("R", fmt.Sprint(n, i)) // a repeated event would keep its number
		e.Namespace, e.Name = namespace, fmt.Sprintf("api-%d", i%7)
		require.NoError(t, r.Emit(context.Background(), e))
	}
}

func seqsOf(evs []types.Event) []int64 {
	var out []int64
	for _, e := range evs {
		out = append(out, e.Seq)
	}
	return out
}

func TestRecorder_ListLatest(t *testing.T) {
	ctx := context.Background()
	r := newTestRecorder(t)
	evs, last, err := r.ListLatest(ctx, "", 5)
	require.NoError(t, err)
	assert.Empty(t, evs)
	assert.Zero(t, last)

	emitN(t, r, "quiet", 2)  // 1, 2
	emitN(t, r, "quiet2", 1) // 3
	emitN(t, r, "busy", 300) // 4 to 303, so more than one byte of the number changes
	for ns, want := range map[string][]int64{
		"": {303, 302, 301}, "busy": {303, 302, 301}, "quiet": {2, 1}, "quiet2": {3}, "none": nil,
	} {
		evs, last, err := r.ListLatest(ctx, ns, 3)
		require.NoError(t, err)
		assert.Equal(t, want, seqsOf(evs), ns)
		assert.Equal(t, int64(303), last)
	}
	evs, _, err = r.ListLatest(ctx, "quiet", -1)
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, seqsOf(evs), "at least one")
}

func TestRecorder_ListSince(t *testing.T) {
	ctx := context.Background()
	r := newTestRecorder(t)
	emitN(t, r, "a", 2) // 1, 2
	emitN(t, r, "b", 2) // 3, 4
	emitN(t, r, "a", 1) // 5
	emitN(t, r, "b", 1) // 6
	for _, tt := range []struct {
		namespace string
		cursor    int64
		limit     int
		want      []int64
		last      int64
	}{
		{"", 0, 10, []int64{1, 2, 3, 4, 5, 6}, 6},
		{"", 4, 10, []int64{5, 6}, 6},
		{"a", 0, 10, []int64{1, 2, 5}, 6},
		{"a", 0, 2, []int64{1, 2}, 2}, // the rest comes with the next call
		{"a", 2, 2, []int64{5}, 6},
		{"b", 6, 10, nil, 6},
		{"none", 0, 10, nil, 6},
		{"a", 7, 10, []int64{1, 2, 5}, 6}, // from another data directory
		{"b", 0, 0, []int64{3}, 3},        // at least one
	} {
		evs, last, err := r.ListSince(ctx, tt.namespace, tt.cursor, tt.limit)
		require.NoError(t, err)
		assert.Equal(t, tt.want, seqsOf(evs), "%+v", tt)
		assert.Equal(t, tt.last, last, "%+v", tt)
	}
}

// One call reads a bounded number of events, and the next one goes on there.
func TestRecorder_ListSinceContinues(t *testing.T) {
	ctx := context.Background()
	r := newTestRecorder(t)
	emitN(t, r, "busy", maxScan)
	emitN(t, r, "quiet", 1)

	evs, last, err := r.ListSince(ctx, "quiet", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, evs)
	require.Equal(t, int64(maxScan), last)
	evs, last, err = r.ListSince(ctx, "quiet", last, 10)
	require.NoError(t, err)
	assert.Len(t, evs, 1)
	assert.Equal(t, int64(maxScan+1), last)
}

// Following events while others are written misses none.
func TestRecorder_ListSinceWhileWriting(t *testing.T) {
	ctx := context.Background()
	r := newTestRecorder(t)
	const n = 3000
	var writers sync.WaitGroup
	for _, ns := range []string{"a", "b"} {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := range n {
				e := mkEvent("R", fmt.Sprint(i))
				e.Namespace = ns
				assert.NoError(t, r.Emit(ctx, e))
			}
		}()
	}
	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()

	var got []types.Event
	var cursor int64
	for finished := false; !finished; {
		select {
		case <-done:
			finished = true // one more read, for the last events
		default:
		}
		evs, last, err := r.ListSince(ctx, "a", cursor, 2*n)
		require.NoError(t, err)
		got = append(got, evs...)
		cursor = last
	}
	require.Len(t, got, n)
	for i, e := range got {
		require.Equal(t, fmt.Sprint(i), e.Message)
	}
}

// Listing while others write, and following from there, shows each event once.
func TestRecorder_ListLatestThenFollowWhileWriting(t *testing.T) {
	ctx := context.Background()
	for range 20 {
		r := newTestRecorder(t)
		const n = 300
		started, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for i := range n {
				assert.NoError(t, r.Emit(ctx, mkEvent("R", fmt.Sprint(i))))
				if i == n/10 {
					close(started)
				}
			}
		}()
		<-started
		evs, last, err := r.ListLatest(ctx, "", n)
		require.NoError(t, err)
		<-done
		after, _, err := r.ListSince(ctx, "", last, n)
		require.NoError(t, err)
		var want []int64
		for i := range int64(n) {
			want = append(want, i+1)
		}
		got := seqsOf(append(evs, after...))
		slices.Sort(got)
		require.Equal(t, want, got)
	}
}

func TestRecorder_Cursors(t *testing.T) {
	r := newTestRecorder(t)
	ctx := context.Background()

	got, err := r.LoadCursor(ctx, "runesight")
	require.NoError(t, err)
	assert.Equal(t, int64(0), got, "unknown consumer reads as 0")

	require.NoError(t, r.SaveCursor(ctx, "runesight", 42))
	got, err = r.LoadCursor(ctx, "runesight")
	require.NoError(t, err)
	assert.Equal(t, int64(42), got)
}

// nextSeq must resume strictly above the largest persisted Seq across
// recorder restarts on the same DB.
func TestRecorder_SeqResumesAcrossRestart(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	r1, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	require.NoError(t, r1.Emit(context.Background(), mkEvent("A", "1")))
	require.NoError(t, r1.Emit(context.Background(), mkEvent("B", "2")))
	// Versions that don't store the highest number leave only the events.
	require.NoError(t, db.Update(func(txn *badger.Txn) error { return txn.Delete([]byte(lastSeqKey)) }))

	r2, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	require.NoError(t, r2.Emit(context.Background(), mkEvent("C", "3")))

	all, _, err := r2.ListSince(context.Background(), "", 0, 10)
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, int64(3), all[2].Seq, "new emit lands above the persisted max")
}

// Expired events don't make the numbers start again: a cursor from before the
// restart would skip the new ones.
func TestRecorder_SeqResumesAfterEventsExpired(t *testing.T) {
	ctx := context.Background()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	r1, err := NewRecorder(db, log.GetDefaultLogger(), Options{TTL: time.Second})
	require.NoError(t, err)
	emitN(t, r1, "a", 3)
	require.Eventually(t, func() bool {
		evs, _, err := r1.ListLatest(ctx, "", 10)
		return err == nil && len(evs) == 0
	}, 10*time.Second, 50*time.Millisecond)

	r2, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	emitN(t, r2, "a", 1)
	evs, _, err := r2.ListSince(ctx, "", 3, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{4}, seqsOf(evs))
}

// The number of an event that couldn't be written is used again after a restart,
// so a follower must not get it as its cursor.
func TestRecorder_FailedWriteIsNotACursor(t *testing.T) {
	ctx := context.Background()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	r1, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	emitN(t, r1, "a", 1)
	tooLong := mkEvent("R", "m")
	tooLong.Name = strings.Repeat("x", 70000)
	require.Error(t, r1.Emit(ctx, tooLong))
	_, cursor, err := r1.ListSince(ctx, "", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), cursor)

	r2, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	emitN(t, r2, "a", 2)
	evs, _, err := r2.ListSince(ctx, "", cursor, 10)
	require.NoError(t, err)
	assert.Len(t, evs, 2)
}

// Per-key ring is bounded — older events are dropped from the cache
// but the store still holds them until TTL.
func TestRecorder_RingBounded(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	r, err := NewRecorder(db, log.GetDefaultLogger(), Options{RingPerKey: 3})
	require.NoError(t, err)

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		require.NoError(t, r.Emit(ctx, mkEvent("R", time.Now().String()+string(rune('a'+i)))))
	}

	got, err := r.ListByResource(ctx, "shared", "Instance", "flo-0", 100)
	require.NoError(t, err)
	assert.Len(t, got, 3, "ring caps cache at RingPerKey")
}

func TestRecorder_EmitRejectsBadInput(t *testing.T) {
	r := newTestRecorder(t)
	err := r.Emit(context.Background(), types.Event{Name: "x"})
	require.Error(t, err)
	err = r.Emit(context.Background(), types.Event{Kind: "x"})
	require.Error(t, err)
}

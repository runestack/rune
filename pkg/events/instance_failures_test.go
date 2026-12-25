package events

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// emitAs emits one event about namespace/api-0, and returns its number.
func emitAs(t *testing.T, r *Recorder, namespace, kind string, level types.EventLevel, reason string) int64 {
	t.Helper()
	r.mu.Lock()
	seq := r.nextSeq
	r.mu.Unlock()
	require.NoError(t, r.Emit(context.Background(), types.Event{Namespace: namespace, Kind: kind, Name: "api-0",
		Service: "api", Level: level, Reason: reason, Message: fmt.Sprint(seq)})) // a repeated one would be folded
	return seq
}

func emitCrash(t *testing.T, r *Recorder, namespace string) int64 {
	t.Helper()
	return emitAs(t, r, namespace, "Instance", types.EventLevelError, "InstanceCrashed")
}

// failures returns the numbers of the events, and the one to go on with.
func failures(t *testing.T, r *Recorder, namespace string, after *int64, limit int) ([]int64, int64) {
	t.Helper()
	evs, last, err := r.ListInstanceFailures(context.Background(), namespace, after, limit)
	require.NoError(t, err)
	return seqsOf(evs), last
}

func num(n int64) *int64 { return &n }

func TestRecorder_ListInstanceFailures(t *testing.T) {
	r := newTestRecorder(t)
	for _, after := range []*int64{nil, num(0)} {
		got, last := failures(t, r, "prod", after, 10)
		assert.Empty(t, got)
		assert.Zero(t, last, "nothing before the next one")
	}

	emitCrash(t, r, "prod2")
	emitCrash(t, r, "test")
	first := emitCrash(t, r, "prod")
	emitAs(t, r, "prod", "Service", types.EventLevelError, "UpdateStalled")
	emitAs(t, r, "prod", "Volume", types.EventLevelError, "ProvisionFailed")
	emitAs(t, r, "", "Node", types.EventLevelError, "UpgradeFailed")
	emitAs(t, r, "prod", "Instance", types.EventLevelWarn, "InitStepSkipped")
	lost := emitAs(t, r, "prod", "Instance", types.EventLevelWarn, "InstanceLost")
	down := emitAs(t, r, "prod", "Instance", types.EventLevelWarn, "InstanceStoppedWhileDown")
	emitAs(t, r, "prod", "Instance", types.EventLevelInfo, "Ready")
	require.NoError(t, r.Emit(context.Background(), mkEventOf("prod", ""))) // which service isn't known
	emitCrash(t, r, "test")

	got, last := failures(t, r, "prod", nil, 10)
	assert.Equal(t, []int64{down, lost, first}, got, "the newest first")
	assert.Equal(t, down, last, "not the number of an event that isn't returned")
	got, last = failures(t, r, "prod", nil, 1)
	assert.Equal(t, []int64{down}, got)
	assert.Equal(t, down, last)

	got, last = failures(t, r, "prod", num(0), 2)
	assert.Equal(t, []int64{first, lost}, got, "the oldest first")
	assert.Equal(t, lost, last)
	got, last = failures(t, r, "prod", &last, 2)
	assert.Equal(t, []int64{down}, got)
	got, last = failures(t, r, "prod", &last, 2)
	assert.Empty(t, got)
	assert.Equal(t, down, last, "there is no more")

	got, _ = failures(t, r, "", num(0), 100)
	assert.Equal(t, []int64{1, 2, first, lost, down, 12}, got, "of every namespace")
	got, last = failures(t, r, "quiet", nil, 10)
	assert.Empty(t, got)
	assert.Zero(t, last, "others have events")
}

func mkEventOf(namespace, service string) types.Event {
	e := mkEvent("InstanceCrashed", "its container exited")
	e.Namespace, e.Service = namespace, service
	return e
}

// ListSince reads at most maxScan events of all namespaces in one call.
func TestRecorder_ListInstanceFailuresAmongManyOthers(t *testing.T) {
	r := newTestRecorder(t)
	first := emitCrash(t, r, "prod")
	emitN(t, r, "test", maxScan+10)
	second := emitCrash(t, r, "prod")
	got, last := failures(t, r, "prod", &first, 10)
	assert.Equal(t, []int64{second}, got)
	assert.Equal(t, second, last)
}

func TestRecorder_ListInstanceFailuresAfterTheyExpired(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	short, err := NewRecorder(db, log.GetDefaultLogger(), Options{TTL: time.Second})
	require.NoError(t, err)
	emitCrash(t, short, "prod")
	old := emitCrash(t, short, "prod")
	require.Eventually(t, func() bool {
		evs, _, err := short.ListInstanceFailures(context.Background(), "prod", nil, 10)
		return err == nil && len(evs) == 0
	}, 10*time.Second, 50*time.Millisecond)

	got, last := failures(t, short, "prod", &old, 10)
	assert.Empty(t, got)
	assert.Equal(t, old, last, "it must not go back")
	_, last = failures(t, short, "prod", nil, 1)
	assert.Zero(t, last)

	r, err := NewRecorder(db, log.GetDefaultLogger(), Options{})
	require.NoError(t, err)
	next := emitCrash(t, r, "prod")
	for _, after := range []int64{0, old} {
		got, last = failures(t, r, "prod", &after, 10)
		assert.Equal(t, []int64{next}, got)
		assert.Equal(t, next, last)
	}
}

// The number is from a data directory that was replaced since.
func TestRecorder_ListInstanceFailuresWithAForeignNumber(t *testing.T) {
	r := newTestRecorder(t)
	got, last := failures(t, r, "prod", num(500), 10)
	assert.Empty(t, got)
	assert.Equal(t, int64(500), last)

	one, two := emitCrash(t, r, "prod"), emitCrash(t, r, "prod")
	emitN(t, r, "test", 600) // the server's numbers are past it already
	got, last = failures(t, r, "prod", num(500), 1)
	assert.Equal(t, []int64{one}, got)
	got, last = failures(t, r, "prod", &last, 1)
	assert.Equal(t, []int64{two}, got)
	assert.Equal(t, two, last)
}

// A failure that repeats gets a new number, and the one before is gone.
func TestRecorder_ListInstanceFailuresThatRepeat(t *testing.T) {
	r := newTestRecorder(t)
	emitCrash(t, r, "prod")
	repeated := mkEventOf("prod", "flo")
	require.NoError(t, r.Emit(context.Background(), repeated))
	_, last := failures(t, r, "prod", nil, 1)
	require.NoError(t, r.Emit(context.Background(), repeated))
	got, _ := failures(t, r, "prod", &last, 10)
	assert.Equal(t, []int64{last + 1}, got)
}

func TestRecorder_ListInstanceFailuresWhileWriting(t *testing.T) {
	r := newTestRecorder(t)
	const n = 1000
	var writers sync.WaitGroup
	var want []int64
	for _, ns := range []string{"prod", "test"} {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := range n {
				e := mkEvent("InstanceCrashed", fmt.Sprint(i))
				e.Namespace, e.Service = ns, "flo"
				assert.NoError(t, r.Emit(context.Background(), e))
			}
		}()
	}
	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()

	var got []int64
	var cursor int64
	for finished := false; !finished; {
		select {
		case <-done:
			finished = true // one more read, for the last events
		default:
		}
		evs, last := failures(t, r, "prod", &cursor, 2*n)
		got = append(got, evs...)
		cursor = last
	}
	want, _ = failures(t, r, "prod", num(0), 2*n)
	require.Len(t, want, n)
	assert.True(t, slices.Equal(want, got), "each of them once, in order")
}

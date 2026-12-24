package watcher

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// flakyWatch ends the first watch, refuses the next ones, and then works.
type flakyWatch struct {
	refusals int
	calls    []time.Time
	back     func()
}

func (f *flakyWatch) Watch(context.Context, string, string, string) (<-chan WatchEvent, error) {
	f.calls = append(f.calls, time.Now())
	events := make(chan WatchEvent)
	switch n := len(f.calls); {
	case n == 1:
		close(events)
	case n <= 1+f.refusals:
		return nil, errors.New("connection refused")
	default:
		f.back()
	}
	return events, nil
}

func newQuickWatcher() *ResourceWatcher {
	w := NewResourceWatcher()
	w.reconnectDelay = 20 * time.Millisecond
	w.SetResourceToRowsRenderer(func([]types.Resource) [][]string { return nil })
	return w
}

func TestResourceWatcher_ReconnectsEverMoreSlowly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := &flakyWatch{refusals: 3, back: cancel}
	require.ErrorIs(t, newQuickWatcher().Watch(ctx, f), context.Canceled, "it must try until it works")
	require.Len(t, f.calls, 5)
	for i, wait := range []time.Duration{20, 40, 80, 160} {
		require.GreaterOrEqual(t, f.calls[i+1].Sub(f.calls[i]), wait*time.Millisecond)
	}
}

func TestResourceWatcher_StopsWhileItWaitsToReconnect(t *testing.T) {
	w := newQuickWatcher()
	w.reconnectDelay = time.Minute
	w.WatchTimeout = 100 * time.Millisecond
	start := time.Now()
	require.NoError(t, w.Watch(context.Background(), &flakyWatch{}))
	require.Less(t, time.Since(start), 5*time.Second)
}

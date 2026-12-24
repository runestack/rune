package orderedlog

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAwaitWrite_ARefusalWritesNothing(t *testing.T) {
	be, _ := newTestBackend(t)
	ctx := context.Background()
	be.opts.RetentionMaxEvents = 2
	for _, k := range []string{"a", "b", "c", "d"} {
		_, err := be.Propose(ctx, &putOp{Key: k, Value: "v"})
		require.NoError(t, err)
	}
	last, oldest := be.lastSeq.Load(), be.minSeq.Load()

	full := errors.New("full")
	be.opts.AwaitWrite = func(context.Context) error { return full }
	_, err := be.Propose(ctx, &putOp{Key: "e", Value: "v"})
	require.ErrorIs(t, err, full)
	require.Equal(t, last, be.lastSeq.Load())
	require.NoError(t, be.pruneOnce(ctx))
	require.Equal(t, oldest, be.minSeq.Load(), "pruning writes too")

	be.opts.AwaitWrite = nil
	require.NoError(t, be.pruneOnce(ctx))
	require.Greater(t, be.minSeq.Load(), oldest)
}

func TestAwaitWrite_AWaitingProposalHoldsUpNoOther(t *testing.T) {
	be, _ := newTestBackend(t)
	type wait struct{}
	waiting, space := make(chan struct{}), make(chan struct{})
	be.opts.AwaitWrite = func(ctx context.Context) error {
		if ctx.Value(wait{}) != nil {
			close(waiting)
			<-space
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := be.Propose(context.WithValue(context.Background(), wait{}, true), &putOp{Key: "a", Value: "v"})
		done <- err
	}()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	}

	other := make(chan error, 1)
	go func() {
		_, err := be.Propose(context.Background(), &putOp{Key: "b", Value: "v"})
		other <- err
	}()
	select {
	case err := <-other:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("held up")
	}
	close(space)
	require.NoError(t, <-done)
}

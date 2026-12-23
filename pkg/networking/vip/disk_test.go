package vip

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/orderedlog"
	"github.com/stretchr/testify/require"
)

func TestAllocate_AWaitForSpaceHoldsUpNoOther(t *testing.T) {
	type wait struct{}
	waiting, space := make(chan struct{}), make(chan struct{})
	var once sync.Once
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(t.TempDir(), "olog")).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	be := orderedlog.NewBadgerBackend(db, orderedlog.BackendOptions{
		Logger: log.NewTestLogger(),
		AwaitWrite: func(ctx context.Context) error {
			if ctx.Value(wait{}) != nil {
				once.Do(func() { close(waiting) })
				<-space
			}
			return nil
		},
	})
	require.NoError(t, be.Open())
	t.Cleanup(func() { _ = be.Close() })
	a, err := New(be, Options{CIDR: "10.96.0.0/24", SkipRouteCheck: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	require.NoError(t, a.Bootstrap(context.Background()))

	done := make(chan error, 1)
	go func() {
		_, err := a.Allocate(context.WithValue(context.Background(), wait{}, true), "waits")
		done <- err
	}()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	}

	other := make(chan error, 1)
	go func() {
		_, err := a.Allocate(context.Background(), "other")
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

// If the space runs out between the wait and the lock, the proposal must not
// wait again while it holds the lock.
func TestAllocate_NeverWaitsForSpaceUnderTheLock(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	guard := store.NewTestDiskGuard(&free)
	var dropAfterNext atomic.Bool
	db, err := badger.Open(badger.DefaultOptions(filepath.Join(t.TempDir(), "olog")).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	be := orderedlog.NewBadgerBackend(db, orderedlog.BackendOptions{
		Logger: log.NewTestLogger(),
		AwaitWrite: func(ctx context.Context) error {
			err := guard.AwaitWrite(ctx)
			if dropAfterNext.CompareAndSwap(true, false) {
				free.Store(100)
			}
			return err
		},
	})
	require.NoError(t, be.Open())
	t.Cleanup(func() { _ = be.Close() })
	a, err := New(be, Options{CIDR: "10.96.0.0/24", SkipRouteCheck: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	require.NoError(t, a.Bootstrap(context.Background()))

	ctx, cancel := store.WithCancelWaitingForDisk(context.Background())
	defer cancel()
	dropAfterNext.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := a.Allocate(ctx, "web")
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, store.ErrDiskSpace)
	case <-time.After(5 * time.Second):
		t.Fatal("waited for space while holding the lock")
	}
}

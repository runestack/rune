package releasectl

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// The uninstall has begun, and half of a release is hard to get rid of.
func TestUninstall_WaitsForSpace(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	c := NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger())
	ctx := context.Background()
	require.NoError(t, c.releases.Create(ctx, &types.Release{Name: "app", Namespace: "default", Revision: 1, Status: types.ReleaseStatusDeployed}))

	free.Store(100)
	done := make(chan error, 1)
	go func() { done <- c.Uninstall(ctx, "default", "app", UninstallOptions{Purge: true}) }()
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	free.Store(2000)
	require.NoError(t, <-done)
}

// The disk stays full for longer than the cast may take.
func TestCast_RecordsItsResultAfterItsTimeIsUp(t *testing.T) {
	var free atomic.Uint64
	free.Store(2000)
	st := store.OpenTestBadgerStore(t, &free)
	recs := &records{repo: repos.NewReleaseRepo(st)}
	ctx := context.Background()
	rel := &types.Release{Name: "app", Namespace: "default", Revision: 1, Operation: "op", Status: types.ReleaseStatusPending}
	require.NoError(t, recs.Save(ctx, rel, 0))

	free.Store(100)
	expired, cancel := context.WithTimeout(store.WaitForDisk(ctx, nil), time.Millisecond)
	defer cancel()
	rel.Status = types.ReleaseStatusFailed
	require.ErrorIs(t, recs.Save(expired, rel, 1), store.ErrDiskSpace)

	free.Store(2000)
	require.Eventually(t, func() bool {
		got, _, err := recs.Get(ctx, "default", "app")
		return err == nil && got.Status == types.ReleaseStatusFailed
	}, 10*time.Second, 20*time.Millisecond)
}

// A release whose result isn't recorded stays pending for good.
func TestCast_RecordsItsResultOnceThereIsSpaceAgain(t *testing.T) {
	for _, detach := range []bool{true, false} {
		var free atomic.Uint64
		free.Store(2000)
		st := store.OpenTestBadgerStore(t, &free)
		o := &blockingOrch{
			FakeOrchestrator: orchestrator.NewFakeOrchestrator(),
			entered:          make(chan struct{}),
			release:          make(chan struct{}),
			honorCtx:         true,
		}
		c := NewController(o, st, log.NewTestLogger())
		c.verifyTimeout = time.Second
		ctx := context.Background()
		spec, p := webRelease(detach)
		go func() { _, _, _ = c.Cast(ctx, spec, p) }()
		<-o.entered
		free.Store(100)
		close(o.release)
		time.Sleep(100 * time.Millisecond)
		free.Store(2000)
		require.Eventually(t, func() bool {
			rel, err := c.releases.GetByName(ctx, "default", "app")
			return err == nil && rel.Status != types.ReleaseStatusPending
		}, 10*time.Second, 20*time.Millisecond, "detach=%v", detach)
		// The store closes with the test, and the cast still uses it.
		require.Eventually(t, func() bool { return c.locks.current("default", "app") == nil }, 10*time.Second, 20*time.Millisecond)
	}
}

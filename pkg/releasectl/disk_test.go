package releasectl

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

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
	}
}

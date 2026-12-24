package releasectl

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// opsOrchestrator answers with fixed deletion operations.
type opsOrchestrator struct {
	*orchestrator.FakeOrchestrator
	ops []*types.DeletionOperation
	err error
}

func (o *opsOrchestrator) ListDeletionOperations(context.Context, string) ([]*types.DeletionOperation, error) {
	return o.ops, o.err
}

// prunedService is a service this release created and then pruned.
func prunedService(t *testing.T, tombstone bool) (*Controller, *opsOrchestrator, *applier, types.OwnerRef) {
	t.Helper()
	ctx := context.Background()
	c, _ := newTestController(t)
	o := &opsOrchestrator{FakeOrchestrator: c.orch.(*orchestrator.FakeOrchestrator)}
	c.orch = o
	o.TombstoneOnDelete(tombstone)
	require.NoError(t, o.CreateService(ctx, stateService("STABLE-ID", "nginx:1", 1)))
	ref := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp}
	require.NoError(t, a.Prune(ctx, ref))
	return c, o, a, ref
}

// An operator's delete that Rune accepted stands, though the release started
// the teardown and then rolled back.
func TestRevert_LeavesADeleteSomeoneElseAlsoAskedFor(t *testing.T) {
	ctx := context.Background()
	c, _, a, ref := prunedService(t, true)
	resp, err := c.orch.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "web"})
	require.NoError(t, err)
	require.True(t, resp.AlreadyDeleting)

	require.NoError(t, a.Revert(ctx, ref))
	svc, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	require.NotNil(t, svc.Metadata.DeletionTimestamp, "the rollback undid an accepted delete")
}

// The same once the teardown has finished and the record is gone.
func TestRevert_DoesNotRecreateADeleteSomeoneElseAlsoAskedFor(t *testing.T) {
	ctx := context.Background()
	op := func(id string, requested bool) *types.DeletionOperation {
		return &types.DeletionOperation{ServiceName: "web", ServiceID: id, Requested: requested}
	}
	for name, tc := range map[string]struct {
		op    *types.DeletionOperation
		comes bool
	}{
		"asked for":             {op("STABLE-ID", true), false},
		"only the release did":  {op("STABLE-ID", false), true},
		"an earlier service's":  {op("EARLIER-ID", true), true},
		"another service's own": {&types.DeletionOperation{ServiceName: "api", ServiceID: "STABLE-ID", Requested: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, o, a, ref := prunedService(t, false)
			o.ops = []*types.DeletionOperation{tc.op}
			require.NoError(t, a.Revert(ctx, ref))
			_, err := c.orch.GetService(ctx, "default", "web")
			require.Equal(t, tc.comes, err == nil)
		})
	}

	t.Run("unknown", func(t *testing.T) {
		c, o, a, ref := prunedService(t, false)
		o.err = errors.New("store is closed")
		require.ErrorContains(t, a.Revert(ctx, ref), "store is closed")
		_, err := c.orch.GetService(ctx, "default", "web")
		require.Error(t, err)
	})
}

// A cast prunes a service and rolls back once the teardown has finished, with
// the real orchestrator: the service returns unless an operator also deleted it.
func TestRevert_AfterARealTeardown(t *testing.T) {
	for name, operatorToo := range map[string]bool{"only the cast": false, "an operator too": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c, st := newTestController(t)
			o, err := orchestrator.NewOrchestrator(orchestrator.OrchestratorOptions{
				Store: st, Logger: log.NewTestLogger(), RunnerManager: manager.NewTestRunnerManager(runner.NewTestRunner())})
			require.NoError(t, err)
			c.orch = o
			require.NoError(t, o.CreateService(ctx, stateService("STABLE-ID", "nginx:1", 0)))
			ref := svcRef("default", "web")
			a := &applier{c: c, stamp: appStamp}
			require.NoError(t, a.Prune(ctx, ref))
			if operatorToo {
				_, err := o.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "web"})
				require.NoError(t, err)
			}

			require.NoError(t, o.Start(ctx, wiring.Node{ID: "n"}))
			defer func() { _ = o.Stop() }()
			gone := func() bool {
				_, err := o.GetService(ctx, "default", "web")
				return err != nil
			}
			require.Eventually(t, gone, 10*time.Second, 5*time.Millisecond)

			require.NoError(t, a.Revert(ctx, ref))
			require.Equal(t, operatorToo, gone())
		})
	}
}

// Nothing rolls an uninstall back, so its deletes stand like an operator's.
func TestPrune_AnUninstallCountsAsAskingForTheDelete(t *testing.T) {
	for _, uninstall := range []bool{false, true} {
		ctx := context.Background()
		c, _ := newTestController(t)
		c.orch.(*orchestrator.FakeOrchestrator).TombstoneOnDelete(true)
		require.NoError(t, c.orch.CreateService(ctx, stateService("STABLE-ID", "nginx:1", 1)))
		a := &applier{c: c, stamp: appStamp, uninstall: uninstall}
		require.NoError(t, a.Prune(ctx, svcRef("default", "web")))
		svc, err := c.orch.GetService(ctx, "default", "web")
		require.NoError(t, err)
		require.Equal(t, uninstall, svc.Metadata.DeletionRequested)
	}
}

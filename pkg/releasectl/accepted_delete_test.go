package releasectl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/release"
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

// An operator who abandons a teardown asked for the delete too, whatever is
// left to abandon and whether the cast's operation was stored.
func TestRevert_AfterAnAbandonedTeardown(t *testing.T) {
	for name, tc := range map[string]struct {
		left  []types.FinalizerType // what the teardown still had to do
		noOps bool                  // storing the cast's operation failed
	}{
		"nothing left":                    {},
		"nothing left, no operation":      {noOps: true},
		"volumes left, no operation":      {left: []types.FinalizerType{types.FinalizerTypeVolumeRelease}, noOps: true},
		"volumes left, with an operation": {left: []types.FinalizerType{types.FinalizerTypeVolumeRelease}},
	} {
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
			var svc types.Service
			require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &svc, func() error {
				svc.Metadata.Finalizers = tc.left
				return nil
			}))
			if tc.noOps {
				ops, err := o.ListDeletionOperations(ctx, "default")
				require.NoError(t, err)
				require.NotEmpty(t, ops)
				for _, op := range ops {
					require.NoError(t, st.Delete(ctx, types.ResourceTypeDeletionOperation, "default", op.ID))
				}
			}
			_, err = o.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "web", AbandonFinalizers: true})
			require.NoError(t, err)

			require.NoError(t, o.Start(ctx, wiring.Node{ID: "n"}))
			defer func() { _ = o.Stop() }()
			require.Eventually(t, func() bool {
				_, err := o.GetService(ctx, "default", "web")
				return err != nil
			}, 10*time.Second, 5*time.Millisecond)

			require.NoError(t, a.Revert(ctx, ref))
			_, err = o.GetService(ctx, "default", "web")
			require.Error(t, err, "the rollback brought it back")
		})
	}
}

// The same through Uninstall itself.
func TestUninstall_AsksForTheDelete(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	c.orch.(*orchestrator.FakeOrchestrator).TombstoneOnDelete(true)
	sref := svcRef("default", "web")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: sref}}}
	payloads := Payloads{Services: map[string]*types.Service{sref.Key(): {Name: "web", Namespace: "default"}}}
	_, _, err := c.Cast(ctx, spec, payloads)
	require.NoError(t, err)
	require.NoError(t, c.Uninstall(ctx, "default", "app", UninstallOptions{Purge: true}))
	svc, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	require.True(t, svc.Metadata.DeletionRequested)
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

// prunedWithDataLoss is a service whose volume data a prune deletes, and the
// context a cancelled cast's rollback runs under.
func prunedWithDataLoss(t *testing.T, gone bool) (context.Context, *opsOrchestrator, *applier, types.OwnerRef) {
	t.Helper()
	c, _ := newTestController(t)
	o := &opsOrchestrator{FakeOrchestrator: c.orch.(*orchestrator.FakeOrchestrator)}
	c.orch = o
	o.TombstoneOnDelete(!gone)
	cancelled, cancel := context.WithCancelCause(context.Background())
	cancel(release.ErrCancelled)
	ctx := context.WithoutCancel(cancelled)
	require.NoError(t, c.classes.Create(ctx, &types.StorageClass{Name: "disk", Driver: "local"}))
	svc := stateService("STABLE-ID", "nginx:1", 1)
	svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{
		StorageClassName: "disk", Size: "1Gi", ReclaimPolicy: types.ReclaimPolicyDelete}}}
	require.NoError(t, o.CreateService(ctx, svc))
	require.NoError(t, c.volumes.Create(ctx, &types.Volume{Name: "data-web-0", Namespace: "default", StorageClassName: "disk",
		Size: "1Gi", ReclaimPolicy: types.ReclaimPolicyDelete, OwnerService: "default/web", Handle: "/vols/web"}))
	ref := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp}
	require.NoError(t, a.Prune(ctx, ref))
	return ctx, o, a, ref
}

// operatorDeletes has an operator delete web: while its teardown runs, or as
// the operation left once it is gone says.
func operatorDeletes(ctx context.Context, t *testing.T, o *opsOrchestrator, gone bool) {
	t.Helper()
	if gone {
		o.ops = []*types.DeletionOperation{{ServiceName: "web", ServiceID: "STABLE-ID", Requested: true}}
		return
	}
	resp, err := o.DeleteService(ctx, &types.DeletionRequest{Namespace: "default", Name: "web"})
	require.NoError(t, err)
	require.True(t, resp.AlreadyDeleting)
}

// A pruned service whose volume data would be lost, rolled back by a cancelled
// cast: an operator's delete stands without an error, whatever the teardown
// has reached; without one, only a teardown that has deleted no volume yet is
// lifted, and otherwise the rollback says why not.
func TestRevert_AnOperatorsDeleteWithDataLoss(t *testing.T) {
	onInstances := []types.FinalizerType{types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup}
	onVolumes := []types.FinalizerType{types.FinalizerTypeVolumeCleanup}
	for _, tc := range []struct {
		name     string
		teardown []types.FinalizerType
		deleting bool
		gone     bool
		refused  string
	}{
		{name: "on instances", teardown: onInstances},
		{name: "on volumes", teardown: onVolumes, deleting: true, refused: "reclaimPolicy: delete"},
		{name: "gone", gone: true, refused: "reclaimPolicy: delete"},
	} {
		for _, operatorToo := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, operator %v", tc.name, operatorToo), func(t *testing.T) {
				ctx, o, a, ref := prunedWithDataLoss(t, tc.gone)
				if operatorToo {
					operatorDeletes(ctx, t, o, tc.gone)
				}
				if !tc.gone {
					require.NoError(t, o.UpdateServiceFunc(ctx, "default", "web", func(s *types.Service) error {
						s.Metadata.Finalizers, s.Metadata.DeletingVolumes = tc.teardown, tc.deleting
						return nil
					}))
				}

				err := a.Revert(ctx, ref)
				after, getErr := o.GetService(ctx, "default", "web")
				live := getErr == nil && after.Metadata.DeletionTimestamp == nil && !after.Metadata.DeletingVolumes
				switch {
				case operatorToo:
					require.NoError(t, err)
					require.False(t, live, "the rollback undid an accepted delete")
				case tc.refused != "":
					require.ErrorContains(t, err, tc.refused)
					require.False(t, live)
				default:
					require.NoError(t, err)
					require.True(t, live)
				}
			})
		}
	}
}

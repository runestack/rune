package releasectl

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `rune stop` returns before a pass has seen scale 0, so a cast that starts the
// service again must end the pause of a slot that kept failing itself, as a
// scale does. One that only changes the scale of a running service must not.
func TestApply_StartingAStoppedServiceEndsItsPauses(t *testing.T) {
	for name, tc := range map[string]struct{ from, to int }{
		"stopped": {0, 1},
		"running": {1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			c, st := newTestController(t)
			ctx := context.Background()
			o, err := orchestrator.NewOrchestrator(orchestrator.OrchestratorOptions{
				Store: st, Logger: log.NewTestLogger(), RunnerManager: manager.NewTestRunnerManager(runner.NewTestRunner())})
			require.NoError(t, err)
			c.orch = o
			stored := stateService("STABLE-ID", "nginx:1", tc.from)
			stored.Metadata = &types.ServiceMetadata{OwnedBy: &appStamp, Generation: 12, TemplateGeneration: 9, LastNonZeroScale: 1}
			require.NoError(t, o.CreateService(ctx, stored))
			ended := time.Now().Add(-time.Second)
			kept := &types.Instance{ID: "k", Name: "web-0", Namespace: "default", ServiceID: "STABLE-ID", ServiceName: "web",
				Status: types.InstanceStatusFailed, FailedAt: &ended, CreatedAt: ended.Add(-time.Minute),
				FailureReason: string(instancectl.RestartReasonFailure), StatusReason: types.ServiceReasonRestartBackoff,
				Metadata: &types.InstanceMetadata{ServiceGeneration: 9, RestartStreak: 3}}
			require.NoError(t, st.Create(ctx, types.ResourceTypeInstance, "default", "k", kept))
			svc, err := o.GetService(ctx, "default", "web")
			require.NoError(t, err)
			require.False(t, instancectl.RestartAt(svc, kept).IsZero(), "paused to begin with")

			ref := svcRef("default", "web")
			a := &applier{c: c, stamp: appStamp, p: Payloads{Services: map[string]*types.Service{
				ref.Key(): stateService("FRESHLY-MINTED", "nginx:1", tc.to)}}}
			require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref}))

			svc, err = o.GetService(ctx, "default", "web")
			require.NoError(t, err)
			require.EqualValues(t, 9, svc.Metadata.TemplateGeneration, "a new version ends the pause anyway")
			require.NoError(t, st.Get(ctx, types.ResourceTypeInstance, "default", "k", kept))
			assert.Equal(t, tc.from == 0, instancectl.RestartAt(svc, kept).IsZero(), "paused")
		})
	}
}

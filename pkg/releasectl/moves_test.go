package releasectl

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// webIn is a cast of the release default/app with its service in namespace.
func webIn(namespace string) (release.ReleaseSpec, Payloads) {
	ref := svcRef(namespace, "web")
	return release.ReleaseSpec{Name: "app", Namespace: "default", FileNamespaces: true, Resources: []release.DesiredResource{{Ref: ref}}},
		Payloads{Services: map[string]*types.Service{ref.Key(): {Name: "web", Namespace: namespace, Image: "nginx"}}}
}

// stillInProd checks that a cast that would have moved the service left it alone.
func stillInProd(t *testing.T, c *Controller) {
	t.Helper()
	svc, err := c.orch.GetService(context.Background(), "prod", "web")
	require.NoError(t, err)
	require.False(t, beingDeleted(svc))
	if moved, err := c.orch.GetService(context.Background(), "default", "web"); err == nil {
		require.True(t, beingDeleted(moved))
	}
}

func TestCast_RefusesToMove(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestController(t)
	spec, p := webIn("prod")
	_, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)

	// As sent by a client that puts everything in the release's namespace.
	spec, p = webIn("default")
	spec.FileNamespaces = false
	plan, err := c.Plan(ctx, spec)
	require.NoError(t, err)
	require.Contains(t, plan.Changes[0].Notes[0], "move it here from prod")
	_, _, err = c.Cast(ctx, spec, p)
	require.ErrorIs(t, err, release.ErrMoves)
	for _, want := range []string{"service web: prod → default", "too old", "update rune and cast with --move"} {
		require.ErrorContains(t, err, want)
	}
	stillInProd(t, c)
	rel, err := c.releases.GetByName(ctx, "default", "app")
	require.NoError(t, err)
	require.Equal(t, 1, rel.Revision, "nothing was recorded")
	require.Equal(t, types.ReleaseStatusDeployed, rel.Status)

	spec.Move = true
	_, _, err = c.Cast(ctx, spec, p)
	require.NoError(t, err)
	_, err = c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
}

// Going back undoes a move without anyone agreeing to one.
func TestCast_ACancelledMoveIsRolledBack(t *testing.T) {
	ctx := context.Background()
	c, _ := newBlockingController(t, true)
	fake := orchestrator.NewFakeOrchestrator()
	c.orch = fake
	spec, p := webIn("prod")
	_, _, err := c.Cast(ctx, spec, p)
	require.NoError(t, err)

	o := &neverReady{FakeOrchestrator: fake, asked: make(chan struct{})}
	c.orch, c.verifyTimeout = o, time.Hour
	spec, p = webIn("default")
	p.Services[svcRef("default", "web").Key()].Scale = 1
	spec.Move, spec.Atomic = true, true
	done := make(chan error, 1)
	go func() {
		_, _, err := c.Cast(ctx, spec, p)
		done <- err
	}()
	next(t, o.asked)
	got, err := cancelWithin(ctx, c, 0)
	require.NoError(t, err)
	require.True(t, got.RolledBack)
	require.ErrorIs(t, next(t, done), release.ErrCancelled)
	stillInProd(t, c)
}

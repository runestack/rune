package reconciler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/types"
)

// stoppingRunner is a runner whose runed is stopped at its nth call.
type stoppingRunner struct {
	*staleRunner
	stop  context.CancelFunc
	n     int
	calls int
}

func (r *stoppingRunner) call(ctx context.Context) error {
	if r.calls++; r.calls == r.n {
		r.stop()
	}
	return ctx.Err()
}

func (r *stoppingRunner) Status(ctx context.Context, inst *types.Instance) (types.InstanceStatus, error) {
	if err := r.call(ctx); err != nil {
		return "", err
	}
	return r.staleRunner.Status(ctx, inst)
}

func (r *stoppingRunner) List(ctx context.Context, ns string) ([]*types.Instance, error) {
	if err := r.call(ctx); err != nil {
		return nil, err
	}
	return r.staleRunner.List(ctx, ns)
}

func (r *stoppingRunner) Create(ctx context.Context, inst *types.Instance) error {
	if err := r.call(ctx); err != nil {
		return err
	}
	return r.staleRunner.Create(ctx, inst)
}

func (r *stoppingRunner) Stop(ctx context.Context, inst *types.Instance, d time.Duration) error {
	if err := r.call(ctx); err != nil {
		return err
	}
	return r.staleRunner.Stop(ctx, inst, d)
}

func (r *stoppingRunner) Remove(ctx context.Context, inst *types.Instance, force bool) error {
	if err := r.call(ctx); err != nil {
		return err
	}
	return r.staleRunner.Remove(ctx, inst, force)
}

var _ runner.Runner = (*stoppingRunner)(nil)

// Whatever runed was doing when it was stopped, the next one finds the
// containers as they were.
func TestReconcile_KeepsContainersWhenRunedStops(t *testing.T) {
	for name, tc := range map[string]struct {
		stateful bool
		hostPort int
	}{"stateless": {}, "hostPort": {hostPort: 8080}, "stateful": {stateful: true}} {
		for n := 1; ; n++ {
			stopped := false
			t.Run(fmt.Sprintf("%s, call %d", name, n), func(t *testing.T) {
				ctx, st, sr, r, svc := repairFixture(t, tc.stateful)
				sr.stale, sr.CreatedInstances = map[string]string{}, nil
				svc.Ports[0].HostPort = tc.hostPort
				require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
				before := instanceIDs(liveInstances(t, ctx, st))

				stopCtx, stop := context.WithCancel(ctx)
				defer stop()
				useRunner(r, st, &stoppingRunner{staleRunner: sr, stop: stop, n: n})
				_ = r.reconcileService(stopCtx, svc)
				stopped = stopCtx.Err() != nil

				useRunner(r, st, sr)
				for range 2 {
					require.NoError(t, r.reconcileService(ctx, svc))
				}
				assert.ElementsMatch(t, before, instanceIDs(liveInstances(t, ctx, st)))
				assert.Empty(t, sr.CreatedInstances)
				assert.Zero(t, sr.stops)
			})
			if !stopped {
				require.Greater(t, n, 4, "nothing was stopped")
				break
			}
		}
	}
}

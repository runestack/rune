package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// ErrNotCancelled is a cancel that didn't stop a cast. The message says why.
var ErrNotCancelled = errors.New("not cancelled")

// ErrStillStopping is a cancel that worked, but whose cast can't finish its
// rollback yet. The message says why.
var ErrStillStopping = errors.New("still stopping")

// ErrCancelDenied is a cancel by someone who may not do what the cast does. It
// doesn't say what that is, as it would name what the cast writes elsewhere.
var ErrCancelDenied = errors.New("cancelling a cast needs the same permissions as the cast, also in the other namespaces it uses")

// because is kind with nothing but the reason as its message.
type because struct {
	kind   error
	reason string
}

func (e *because) Error() string        { return e.reason }
func (e *because) Is(target error) bool { return target == e.kind }

func notCancelled(format string, args ...any) error {
	return &because{ErrNotCancelled, fmt.Sprintf(format, args...)}
}

// Cancelled is a cast that Cancel stopped.
type Cancelled struct {
	Revision   int
	RolledBack bool // it was atomic, and all of its changes were undone
	Unrecorded bool // it had changed nothing yet, not even the release
}

// Cancel stops the cast that holds the release, waits until it has cleaned up,
// and needs the permissions of that cast. If revision isn't 0, only the cast of
// that revision is stopped. The cleanup goes on if ctx ends.
func (c *Controller) Cancel(ctx context.Context, namespace, name string, revision int) (*Cancelled, error) {
	// All that follows is about this one hold, so a cast that takes the release
	// after it is never touched.
	hold := c.locks.current(namespace, name)
	key := namespace + "/" + name
	if hold == nil {
		return nil, notCancelled("no cast of %s is in progress", key)
	}
	if hold.Op == opUninstall {
		return nil, notCancelled("an uninstall of %s is in progress, and that can't be cancelled", key)
	}
	select {
	case <-hold.cancellable:
	case <-hold.done: // refused before it did anything
		return nil, notCancelled("no cast of %s is in progress", key)
	case <-time.After(c.admitWait):
		return nil, notCancelled("not cancelled: the cast of %s is still being checked, and has changed nothing yet. Try again in a moment", key)
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	if err := hold.admit(ctx); err != nil {
		if authz.IsDenied(err) {
			return nil, ErrCancelDenied
		}
		return nil, err
	}
	running := c.locks.revision(hold)
	if revision != 0 && revision != running {
		return nil, notCancelled("revision %d of %s is not in progress, revision %d is", revision, key, running)
	}

	c.log.Info("Cancelling a cast", log.Str("release", key), log.Int("revision", running), log.Str("by", authctx.SubjectFrom(ctx)))
	hold.cancel(release.ErrCancelled)
	if err := c.awaitStop(ctx, hold); err != nil {
		return nil, err
	}

	switch err := hold.err; {
	case err == nil:
		return nil, notCancelled("revision %d of %s was deployed before it could be cancelled", running, key)
	case errors.Is(err, errDeployedUnrecorded):
		return nil, notCancelled("revision %d of %s was deployed before it could be cancelled. "+
			"The server's disk is full, so the release shows as pending until there is space again", running, key)
	case !errors.Is(err, release.ErrCancelled):
		return nil, notCancelled("revision %d of %s failed before it could be cancelled: %v", running, key, err)
	case errors.Is(err, release.ErrRollbackIncomplete):
		return nil, fmt.Errorf("revision %d of %s: %w", running, key, err)
	}
	return &Cancelled{Revision: running, RolledBack: hold.atomic && hold.recorded, Unrecorded: !hold.recorded}, nil
}

// awaitStop waits until the cancelled cast has cleaned up. It gives up early if
// that is a rollback which needs disk space, as someone has to free it.
func (c *Controller) awaitStop(ctx context.Context, hold *releaseHold) error {
	key := hold.Namespace + "/" + hold.Name
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-hold.done:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("revision %d of %s is still stopping: %w", c.locks.revision(hold), key, ctx.Err())
		case <-tick.C:
			if err := store.DiskGuardOf(c.store).CheckWrite(); hold.atomic && err != nil {
				left := time.Until(hold.Started.Add(c.castTimeout + release.CleanupTimeout)).Round(time.Second)
				return &because{ErrStillStopping, fmt.Sprintf("revision %d of %s is cancelled, but its rollback waits for disk space. "+
					"If there is enough within %s, it finishes by itself: %v", c.locks.revision(hold), key, left, err)}
			}
		}
	}
}

// cancellableOnce is admitter, and lets the cast be cancelled once it is
// admitted, by whom the same checks let through.
func (c *Controller) cancellableOnce(hold *releaseHold, atomic bool, p Payloads) release.Admit {
	admit := c.admitter(p)
	return func(ctx context.Context, plan *release.Plan) error {
		if err := admit(ctx, plan); err != nil {
			return err
		}
		// Copies, as the cast goes on to write both.
		planned := *plan
		planned.Changes = slices.Clone(plan.Changes)
		asked := Payloads{Services: map[string]*types.Service{}, Volumes: map[string]*types.Volume{}}
		for key, svc := range p.Services {
			s := *svc
			asked.Services[key] = &s
		}
		for key, vol := range p.Volumes {
			v := *vol
			asked.Volumes[key] = &v
		}
		hold.allowCancel(atomic, func(ctx context.Context) error {
			if err := c.admit(ctx, asked); err != nil {
				return err
			}
			if err := c.admitPlan(ctx, &planned); err != nil {
				return err
			}
			return c.admitEndsKeep(ctx, &planned)
		})
		return nil
	}
}

// orCancelled is err, unless ctx ended because the cast was cancelled.
func orCancelled(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), release.ErrCancelled) {
		return release.ErrCancelled
	}
	return err
}

package releasectl

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
)

// ErrNotCancelled is a cancel that didn't stop a cast. The message says why.
var ErrNotCancelled = errors.New("not cancelled")

// ErrCancelDenied is a cancel by someone who may not do what the cast does. It
// doesn't say what that is, as it would name what the cast writes elsewhere.
var ErrCancelDenied = errors.New("cancelling a cast needs the same permissions as the cast, also in the other namespaces it uses")

// notCancelled is ErrNotCancelled with nothing but the reason as its message.
type notCancelled struct{ reason string }

func (e *notCancelled) Error() string        { return e.reason }
func (e *notCancelled) Is(target error) bool { return target == ErrNotCancelled }

// Cancelled is a cast that Cancel stopped.
type Cancelled struct {
	Revision   int
	RolledBack bool // it was atomic, and all of its changes were undone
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
		return nil, &notCancelled{"no cast of " + key + " is in progress"}
	}
	if hold.Op == opUninstall {
		return nil, &notCancelled{"an uninstall of " + key + " is in progress, and that can't be cancelled"}
	}
	select {
	case <-hold.cancellable:
	case <-hold.done: // refused before it did anything
		return nil, &notCancelled{"no cast of " + key + " is in progress"}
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
		return nil, &notCancelled{fmt.Sprintf("revision %d of %s is not in progress, revision %d is", revision, key, running)}
	}

	c.log.Info("Cancelling a cast", log.Str("release", key), log.Int("revision", running), log.Str("by", authctx.SubjectFrom(ctx)))
	hold.cancel(release.ErrCancelled)
	select {
	case <-hold.done:
	case <-ctx.Done():
		return nil, fmt.Errorf("revision %d of %s is still stopping: %w", running, key, ctx.Err())
	}

	switch err := hold.err; {
	case err == nil:
		return nil, &notCancelled{fmt.Sprintf("revision %d of %s was deployed before it could be cancelled", running, key)}
	case !errors.Is(err, release.ErrCancelled):
		return nil, &notCancelled{fmt.Sprintf("revision %d of %s failed before it could be cancelled: %v", running, key, err)}
	case errors.Is(err, release.ErrRollbackIncomplete):
		return nil, fmt.Errorf("revision %d of %s: %w", running, key, err)
	}
	return &Cancelled{Revision: running, RolledBack: hold.atomic}, nil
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

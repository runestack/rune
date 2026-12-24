package instance

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// teardowns knows which instances are being torn down right now. Their stored
// status can't tell: a runed that is killed leaves it at Terminating. Time
// can't either, as a drain can take an hour and a stop can hang.
type teardowns struct {
	mu      sync.Mutex
	running map[string]int // by instance ID
}

// begin counts a teardown of id until end is called.
func (t *teardowns) begin(id string) (end func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.add(id)
}

// beginAlone is begin, unless id is already being torn down.
func (t *teardowns) beginAlone(id string) (end func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running[id] > 0 {
		return nil, false
	}
	return t.add(id), true
}

// active tells whether id is being torn down.
func (t *teardowns) active(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.running[id] > 0
}

// add needs t.mu.
func (t *teardowns) add(id string) (end func()) {
	if t.running == nil {
		t.running = map[string]int{}
	}
	t.running[id]++
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.running[id]--; t.running[id] == 0 {
			delete(t.running, id)
		}
	}
}

// FinishTeardown deletes an instance whose teardown was abandoned: it is
// marked Terminating, but nothing is tearing it down. It reports false for any
// other instance, and leaves that alone.
//
// With keepIfRunning, it returns ErrInstanceKept if the container could be
// neither stopped nor removed. The instance stays Terminating then.
func (c *Controller) FinishTeardown(ctx context.Context, instance *types.Instance, keepIfRunning bool) (bool, error) {
	end, ok := c.teardowns.beginAlone(instance.ID)
	if !ok {
		return false, nil
	}
	defer end()

	// The teardown can have ended since the caller read the instance.
	current, err := c.store.GetInstanceByID(ctx, instance.Namespace, instance.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read instance: %w", err)
	}
	if current.Status != types.InstanceStatusTerminating {
		return false, nil
	}
	mode := deleteAnyway
	if keepIfRunning {
		mode = leaveTerminating
	}
	return true, c.deleteInstance(ctx, instance, mode)
}

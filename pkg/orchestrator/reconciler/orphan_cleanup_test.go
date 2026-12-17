package reconciler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// A container that Docker can't remove must not keep the others around.
func TestOrphanCleanupGoesOnAfterAFailure(t *testing.T) {
	stuck := errors.New("failed to remove instance")
	var deleted []string
	fake := instancectl.NewFakeController()
	fake.DeleteInstanceFunc = func(_ context.Context, in *types.Instance) error {
		deleted = append(deleted, in.ID)
		if in.ID == "stuck" {
			return stuck
		}
		return nil
	}
	r := New(store.NewTestStore(), fake, nil, log.NewTestLogger())
	err := r.cleanUpOrphanedInstances(context.Background(), []*types.Instance{{ID: "stuck"}, nil, {ID: "other"}})
	assert.ErrorIs(t, err, stuck)
	assert.Equal(t, []string{"stuck", "other"}, deleted)
}

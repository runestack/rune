package gpu_test

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/orchestrator/gpu"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

type updateFailStore struct {
	*store.TestStore
	failure error
}

func (s updateFailStore) UpdateFunc(context.Context, types.ResourceType, string, string, interface{}, func() error, ...store.UpdateOption) error {
	return s.failure
}

// A release that cannot read the ledger must fail, not report "no ledger,
// nothing held": taken as done, the reservation is never released.
func TestRelease_AFailedLedgerReadIsNotNothingHeld(t *testing.T) {
	ctx := context.Background()
	assert.NoError(t, gpu.NewAdmitter(store.NewTestStore()).Release(ctx, "node-1", "i-1"), "no ledger")

	failure := errors.New("file with ID: 3 not found")
	err := gpu.NewAdmitter(updateFailStore{TestStore: store.NewTestStore(), failure: failure}).Release(ctx, "node-1", "i-1")
	assert.ErrorIs(t, err, failure)
}

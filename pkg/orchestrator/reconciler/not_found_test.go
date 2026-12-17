package reconciler

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

type getFailStore struct {
	*store.TestStore
	failure error
}

func (s getFailStore) Get(context.Context, types.ResourceType, string, string, interface{}) error {
	return s.failure
}

// A sync that cannot read the service must fail so the key is requeued, not
// report it deleted and drop the reconcile.
func TestSyncService_AFailedReadIsRequeued(t *testing.T) {
	ctx := context.Background()
	r := New(store.NewTestStore(), nil, nil, log.NewTestLogger())
	assert.NoError(t, r.syncService(ctx, "default/web"), "a deleted service")

	failure := errors.New("file with ID: 3 not found")
	r = New(getFailStore{TestStore: store.NewTestStore(), failure: failure}, nil, nil, log.NewTestLogger())
	assert.ErrorIs(t, r.syncService(ctx, "default/web"), failure)
}

package volume

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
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

// A controller that cannot re-read the volume or snapshot must fail the
// event, not take the record as deleted and drop the work.
func TestControllers_AFailedReReadIsNotADelete(t *testing.T) {
	ctx := context.Background()
	failure := errors.New("file with ID: 3 not found")
	for _, missing := range []bool{true, false} {
		var st store.Store = store.NewTestStore()
		if !missing {
			st = getFailStore{TestStore: store.NewTestStore(), failure: failure}
		}
		vc := &volumeController{store: st, logger: log.NewTestLogger()}
		sc := &snapshotController{store: st, logger: log.NewTestLogger(), drivers: map[string]driver.Driver{}}
		errs := map[string]error{
			"volume": vc.handle(ctx, store.WatchEvent{Type: store.WatchEventUpdated, ResourceType: types.ResourceTypeVolume,
				Namespace: "default", Name: "data"}),
			"snapshot": sc.handle(ctx, store.WatchEvent{Type: store.WatchEventUpdated, ResourceType: types.ResourceTypeSnapshot,
				Namespace: "default", Name: "s1"}),
		}
		for kind, err := range errs {
			if missing {
				assert.NoError(t, err, "%s deleted since", kind)
			} else {
				assert.ErrorIs(t, err, failure, kind)
			}
		}
	}
}

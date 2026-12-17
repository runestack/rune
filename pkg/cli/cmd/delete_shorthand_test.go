package cmd

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errMissing = fmt.Errorf("resource %w", client.ErrNotFound)

// stubKinds returns five kinds that answer errs in order (nil = deleted),
// and the calls made, each with the ignoreNotFound it saw.
func stubKinds(errs ...error) ([]deleteKind, *[]bool) {
	var calls []bool
	kinds := make([]deleteKind, len(errs))
	for i, err := range errs {
		err := err
		kinds[i] = func(_ context.Context, _ string, opts *deleteOptions) error {
			calls = append(calls, opts.ignoreNotFound)
			return err
		}
	}
	return kinds, &calls
}

// A dry run tries only the service: the other kinds have no dry run and
// would really be deleted.
func TestDeleteShorthand_ADryRunStopsAfterTheService(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		kinds, calls := stubKinds(errMissing, nil, nil, nil, nil)
		err := deleteShorthand(context.Background(), "x", &deleteOptions{dryRun: true, ignoreNotFound: ignore}, kinds)
		assert.Len(t, *calls, 1, "ignore=%v: a dry run went past the service", ignore)
		if ignore {
			assert.NoError(t, err)
		} else {
			assert.ErrorIs(t, err, client.ErrNotFound)
		}
	}
}

// Any failure other than NotFound ends the search at the kind that failed:
// it cannot tell us the name is free, and moving on could delete another
// kind by the same name.
func TestDeleteShorthand_AnyOtherErrorStopsTheSearch(t *testing.T) {
	failures := map[string]error{
		"in use":            errors.New("failed precondition: volume ns/x is in use by instance ns/a (code 9)"),
		"raced":             errors.New("delete: volume ns/x changed while deleting; retry (code 10)"),
		"permission denied": errors.New("permission denied: secrets:delete (code 7)"),
		"corrupt read":      errors.New("delete: file with ID: 3 not found (code 13)"),
	}
	for name, failure := range failures {
		for at := 0; at < 5; at++ {
			errs := []error{errMissing, errMissing, errMissing, errMissing, errMissing}
			errs[at] = failure
			kinds, calls := stubKinds(errs...)
			err := deleteShorthand(context.Background(), "x", &deleteOptions{ignoreNotFound: true}, kinds)
			assert.Same(t, failure, err, "%s at step %d", name, at)
			assert.Len(t, *calls, at+1, "%s at step %d: the search went on", name, at)
		}
	}
}

// Only NotFound moves on, and the first kind that has the name ends it.
func TestDeleteShorthand_NotFoundMovesOnToTheKindThatHasIt(t *testing.T) {
	for at := 0; at < 5; at++ {
		errs := []error{errMissing, errMissing, errMissing, errMissing, errMissing}
		errs[at] = nil
		kinds, calls := stubKinds(errs...)
		require.NoError(t, deleteShorthand(context.Background(), "x", &deleteOptions{}, kinds))
		assert.Len(t, *calls, at+1)
	}
}

// --ignore-not-found applies once, after every kind is missing; each kind
// is tried with it off, so a missing service does not end the search.
func TestDeleteShorthand_IgnoreNotFoundAppliesAtTheEnd(t *testing.T) {
	kinds, calls := stubKinds(errMissing, errMissing, errMissing, errMissing, errMissing)
	require.NoError(t, deleteShorthand(context.Background(), "x", &deleteOptions{ignoreNotFound: true}, kinds))
	assert.Equal(t, []bool{false, false, false, false, false}, *calls)

	kinds, _ = stubKinds(errMissing, errMissing, errMissing, errMissing, errMissing)
	err := deleteShorthand(context.Background(), "x", &deleteOptions{}, kinds)
	assert.ErrorIs(t, err, client.ErrNotFound)
}

// The real list starts with the service, which the dry-run stop relies on.
func TestShorthandKinds_StartWithTheService(t *testing.T) {
	require.Len(t, shorthandKinds, 5)
	assert.Equal(t, fmt.Sprintf("%p", runServiceDelete), fmt.Sprintf("%p", shorthandKinds[0]))
}

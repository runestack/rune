package events

import (
	"context"
	"errors"
	"testing"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestRecorder_KeepsARefusedEventInMemoryOnly(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	defer db.Close()
	full := errors.New("full")
	r, err := NewRecorder(db, log.NewTestLogger(), Options{CheckWrite: func() error { return full }})
	require.NoError(t, err)

	ctx := context.Background()
	require.NoError(t, r.Emit(ctx, mkEvent("OOMKilled", "x")), "an error would be logged for every event")
	require.Len(t, r.cache, 1)
	require.ErrorIs(t, r.SaveCursor(ctx, "c", 1), full)
	require.NoError(t, db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Rewind()
		require.False(t, it.Valid(), "something was written")
		return nil
	}))
}

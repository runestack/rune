package store

import (
	"context"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestBadgerStore_ReadsFailOnceItIsClosed(t *testing.T) {
	s := NewBadgerStore(log.NewTestLogger())
	require.NoError(t, s.Open(t.TempDir()))
	require.NoError(t, s.Close())
	ctx := context.Background()
	var volumes []types.Volume
	require.ErrorIs(t, s.List(ctx, types.ResourceTypeVolume, "default", &volumes), badger.ErrDBClosed)
	require.ErrorIs(t, s.ListAll(ctx, types.ResourceTypeVolume, &volumes), badger.ErrDBClosed)
	_, err := s.GetHistory(ctx, types.ResourceTypeVolume, "default", "data")
	require.ErrorIs(t, err, badger.ErrDBClosed)
}

func TestNewIterator_PassesOnOtherPanics(t *testing.T) {
	s := NewBadgerStore(log.NewTestLogger())
	require.NoError(t, s.Open(t.TempDir()))
	defer s.Close()
	txn := s.db.NewTransaction(false)
	txn.Discard()
	require.PanicsWithValue(t, badger.ErrDiscardedTxn, func() { _, _ = newIterator(txn, badger.DefaultIteratorOptions) })
}

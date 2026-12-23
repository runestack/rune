package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// Another program takes all the space again and again while clients write. A
// failure is no failed assertion: Badger gets SIGBUS and the test binary dies.
// It needs a small disk of its own in RUNE_TEST_SMALL_DISK.
//
// The clients write less than Badger flushes at a time. If another program
// takes the last byte during a flush, Badger still crashes, and no check before
// a write can prevent that.
func TestBadgerStore_SurvivesAFullDisk(t *testing.T) {
	disk := os.Getenv("RUNE_TEST_SMALL_DISK")
	if disk == "" {
		t.Skip("RUNE_TEST_SMALL_DISK is not set")
	}
	_, size, err := diskSpace(disk)
	require.NoError(t, err)
	require.Less(t, size, uint64(3<<30), "this test fills %s", disk)

	limit := DefaultMinFreeDiskMB
	s := NewBadgerStoreWithOptions(log.NewTestLogger(), StoreOptions{MinFreeDiskMB: &limit})
	path := filepath.Join(disk, "store")
	require.NoError(t, s.Open(path))
	s.Disk().Start()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var confirmed []string
	refused := 0
	for c := range 4 {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				data := make([]byte, 750)
				_, _ = rand.Read(data)
				name := fmt.Sprintf("c%d-%d", c, i)
				err := s.Create(ctx, types.ResourceTypeConfigmap, "default", name, &types.Configmap{
					Name: name, Namespace: "default", Data: map[string]string{"a": base64.StdEncoding.EncodeToString(data)},
				})
				mu.Lock()
				if err == nil {
					confirmed = append(confirmed, name)
				} else if errors.Is(err, ErrDiskSpace) {
					refused++
				} else {
					t.Errorf("unexpected error: %v", err)
				}
				mu.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	fill, err := os.Create(filepath.Join(disk, "fill"))
	require.NoError(t, err)
	defer fill.Close()
	for ctx.Err() == nil {
		if free, _, err := diskSpace(disk); err == nil && free > 0 {
			_ = syscall.Fallocate(int(fill.Fd()), 0, 0, int64(free))
		}
		time.Sleep(100 * time.Millisecond)
		require.NoError(t, fill.Truncate(0))
		time.Sleep(200 * time.Millisecond)
	}
	wg.Wait()
	require.NotEmpty(t, confirmed)
	require.NotZero(t, refused)

	require.NoError(t, s.Close())
	s = NewBadgerStore(log.NewTestLogger())
	require.NoError(t, s.Open(path))
	defer s.Close()
	for _, name := range confirmed {
		var cm types.Configmap
		require.NoError(t, s.Get(context.Background(), types.ResourceTypeConfigmap, "default", name, &cm), name)
	}
	t.Logf("%d confirmed, %d refused", len(confirmed), refused)
}

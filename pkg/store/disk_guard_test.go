package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

const testMB = 1 << 20

func testGuard(freeMB *atomic.Uint64, logger log.Logger) *DiskGuard {
	g := NewTestDiskGuard(freeMB)
	g.logger = logger
	return g
}

func TestDiskGuard_Levels(t *testing.T) {
	var free atomic.Uint64
	g := testGuard(&free, log.NewLogger())
	for _, tc := range []struct {
		free       uint64
		level      DiskLevel
		add, write bool // allowed
	}{
		{1024, DiskOK, true, true},
		{1023, DiskLow, true, true},
		{512, DiskLow, true, true},
		{511, DiskNoAdd, false, true},
		{256, DiskNoAdd, false, true},
		{255, DiskNoSave, false, false},
		{0, DiskNoSave, false, false},
	} {
		free.Store(tc.free)
		require.Equal(t, tc.level, g.levelOf(tc.free*testMB), "%d MB", tc.free)
		var codes []string
		for _, w := range g.Warnings() {
			codes = append(codes, w.Code)
			require.Equal(t, tc.level == DiskNoSave, w.Error, "%d MB", tc.free)
			require.Contains(t, w.Action, "min_free_disk_mb")
		}
		require.Equal(t, map[DiskLevel][]string{DiskLow: {"disk-low"}, DiskNoAdd: {"disk-nearly-full"}, DiskNoSave: {"disk-full"}}[tc.level], codes, "%d MB", tc.free)
		require.Equal(t, tc.add, g.CheckAdd() == nil, "add at %d MB", tc.free)
		require.Equal(t, tc.write, g.CheckWrite() == nil, "write at %d MB", tc.free)
	}
	require.ErrorIs(t, g.CheckAdd(), ErrDiskSpace)
	require.ErrorContains(t, g.CheckWrite(), "0 MB free on the disk of /data")
	for _, text := range []string{"docker system df", "min_free_disk_mb"} {
		require.ErrorContains(t, g.CheckWrite(), text)
		free.Store(300)
		require.ErrorContains(t, g.CheckAdd(), text)
		free.Store(0)
	}
}

func TestDiskGuard_AllowsWhatItCannotJudge(t *testing.T) {
	var none *DiskGuard
	none.Start()
	require.NoError(t, none.CheckAdd())
	require.NoError(t, none.CheckWrite())
	none.Stop()

	var free atomic.Uint64
	g := testGuard(&free, log.NewLogger())
	g.active.Store(false)
	require.NoError(t, g.CheckWrite(), "before Start")

	g.active.Store(true)
	g.space = func(string) (uint64, uint64, error) { return 0, 0, errors.New("unreadable") }
	require.NoError(t, g.CheckWrite(), "free space unreadable")
}

func TestNewDiskGuard_Limits(t *testing.T) {
	off, set := 0, 100
	logger := log.NewLogger()
	require.Nil(t, newDiskGuard(t.TempDir(), &off, logger))
	require.Nil(t, newDiskGuard("/does/not/exist", nil, logger))

	g := newDiskGuard(t.TempDir(), &set, logger)
	require.Equal(t, []uint64{100 * testMB, 50 * testMB, 200 * testMB}, []uint64{g.minAdd, g.minAll, g.warn})

	for totalMB, want := range map[uint64]uint64{600: 160, 1600: 160, 3000: 300, 5120: 512, 100_000: 512} {
		require.Equal(t, want, defaultMinFree(totalMB*testMB)/testMB, "%d MB disk", totalMB)
	}
}

// At a full disk every poll would otherwise log, and so would free space that
// moves a little around a limit.
func TestDiskGuard_LogsEachLevelOnce(t *testing.T) {
	var out bytes.Buffer
	var free atomic.Uint64
	free.Store(2000)
	g := testGuard(&free, log.NewLogger(log.WithOutput(log.NewConsoleOutput(log.WithCustomWriter(&out), log.WithCustomErrorWriter(&out)))))
	steps := []uint64{2000, 400, 400, 513, 510, 520, 100, 100, 260, 250, 400, 600, 2000, 2000}
	for _, f := range steps {
		free.Store(f)
		g.poll()
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "}{")
	require.Len(t, lines, 5, out.String())
	for i, want := range []string{"nearly full", "is full", "nearly full", "filling up", "space again"} {
		require.Contains(t, lines[i], want)
	}
}

func TestBadgerStore_RefusesEveryWriteOnAFullDisk(t *testing.T) {
	ctx := context.Background()
	s := NewBadgerStore(log.NewLogger())
	require.NoError(t, s.Open(t.TempDir()))
	defer s.Close()
	var free atomic.Uint64
	free.Store(2000)
	s.disk = NewTestDiskGuard(&free)
	cm := &types.Configmap{Name: "a", Namespace: "default", Data: map[string]string{"k": "v"}}
	require.NoError(t, s.Create(ctx, types.ResourceTypeConfigmap, "default", "a", cm))

	free.Store(255)
	kind := types.ResourceTypeConfigmap
	var got types.Configmap
	ok := func() error { return nil }
	for name, err := range map[string]error{
		"Create":     s.Create(ctx, kind, "default", "b", cm),
		"Update":     s.Update(ctx, kind, "default", "a", cm),
		"UpdateFunc": s.UpdateFunc(ctx, kind, "default", "a", &got, func() error { got.Data = nil; return nil }),
		"DeleteFunc": s.DeleteFunc(ctx, kind, "default", "a", &got, ok),
		"Delete":     s.Delete(ctx, kind, "default", "a"),
		"Transaction": s.Transaction(ctx, func(tx Transaction) error {
			return tx.Delete(kind, "default", "a")
		}),
	} {
		require.ErrorIs(t, err, ErrDiskSpace, name)
	}

	var kept types.Configmap
	require.NoError(t, s.Get(ctx, kind, "default", "a", &kept))
	require.Equal(t, cm.Data, kept.Data)

	free.Store(256)
	require.NoError(t, s.Delete(ctx, kind, "default", "a"), "goes on without a restart")
}

func TestDiskGuard_BackgroundWritesWait(t *testing.T) {
	defer func(d time.Duration) { diskWaitInterval = d }(diskWaitInterval)
	diskWaitInterval = time.Millisecond
	var free atomic.Uint64
	s := OpenTestBadgerStore(t, &free)
	ctx, cancel := WithCancelWaitingForDisk(context.Background())
	create := func(ctx context.Context, name string) chan error {
		done := make(chan error, 1)
		go func() {
			done <- s.Create(ctx, types.ResourceTypeConfigmap, "default", name, &types.Configmap{Name: name, Namespace: "default"})
		}()
		return done
	}

	done := create(ctx, "a")
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	free.Store(300)
	require.NoError(t, <-done)

	free.Store(0)
	done = create(ctx, "b")
	uncancelled := create(context.WithoutCancel(ctx), "c")
	cancel() // runed is stopping
	err := <-done
	require.ErrorIs(t, err, ErrDiskSpace)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case err := <-uncancelled:
		require.ErrorIs(t, err, ErrDiskSpace)
	case <-time.After(5 * time.Second):
		t.Fatal("a write with context.WithoutCancel keeps runed from stopping")
	}
}

func TestDiskGuard_StartAndStop(t *testing.T) {
	s := NewBadgerStore(log.NewLogger())
	require.NoError(t, s.Open(t.TempDir()))
	require.NotNil(t, DiskGuardOf(s))
	s.Disk().Start()
	done := make(chan struct{})
	go func() { _ = s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close waits for the guard")
	}
	require.Nil(t, DiskGuardOf(NewTestStore()))
}

// fakeDisk replaces the size and free space of every disk.
func fakeDisk(t *testing.T, space func() (free, total uint64, err error)) {
	t.Helper()
	old := diskSpace
	diskSpace = func(string) (uint64, uint64, error) { return space() }
	t.Cleanup(func() { diskSpace = old })
}

func TestBadgerStore_DoesNotOpenOnAFullDisk(t *testing.T) {
	free := uint64(minFreeToOpen - 1)
	fakeDisk(t, func() (uint64, uint64, error) { return free, 10 << 30, nil })
	dir := t.TempDir()
	s := NewBadgerStore(log.NewTestLogger())
	require.ErrorIs(t, s.Open(dir), ErrDiskSpace)

	free = minFreeToOpen
	require.NoError(t, s.Open(dir))
	require.NoError(t, s.Close())
}

func TestBadgerStore_OpensOnADiskOfUnknownSize(t *testing.T) {
	fakeDisk(t, func() (uint64, uint64, error) { return 0, 0, errors.New("reports no size") })
	s := NewBadgerStore(log.NewTestLogger())
	require.NoError(t, s.Open(t.TempDir()))
	require.Nil(t, s.Disk())
	require.NoError(t, s.Close())
}

// Badger writes what it has in memory when it closes.
func TestBadgerStore_LeavesBadgerOpenOnAFullDisk(t *testing.T) {
	var free atomic.Uint64
	free.Store(100)
	s := OpenTestBadgerStore(t, &free)
	require.NoError(t, s.Close())
	require.False(t, s.db.IsClosed())

	free.Store(2000)
	require.NoError(t, s.Close())
	require.True(t, s.db.IsClosed())
}

func TestDiskGuard_SmallWritesGoOnLonger(t *testing.T) {
	var free atomic.Uint64
	g := NewTestDiskGuard(&free)
	for mb, ok := range map[uint64]bool{255: true, 128: true, 127: false, 0: false} {
		free.Store(mb)
		require.Equal(t, ok, g.AwaitWrite(SmallWrites(context.Background())) == nil, "%d MB", mb)
		require.Error(t, g.AwaitWrite(context.Background()), "%d MB", mb)
	}

	g.minAll = 100 * testMB // Badger needs some room whatever the limit is
	for mb, ok := range map[uint64]bool{99: true, 80: true, 79: false} {
		free.Store(mb)
		require.Equal(t, ok, g.AwaitWrite(SmallWrites(context.Background())) == nil, "%d MB", mb)
	}
}

func TestDiskGuard_WaitingEndsWhenTheStoreCloses(t *testing.T) {
	var free atomic.Uint64
	g := NewTestDiskGuard(&free)
	done := make(chan error, 1)
	go func() { done <- g.AwaitWrite(WaitForDisk(context.Background(), nil)) }()
	g.Stop()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrDiskSpace)
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}

func TestDiskGuard_CheckCopy(t *testing.T) {
	var none *DiskGuard
	require.NoError(t, none.CheckCopy(t.TempDir(), testMB))

	realFiles := diskFiles
	t.Cleanup(func() { diskFiles = realFiles })
	freeFiles, limited := uint64(20_000), true
	diskFiles = func(string) (uint64, uint64, bool) { return freeFiles, 1_000_000, limited }
	free, asked := uint64(600), ""
	limit := 300
	for name, tc := range map[string]struct {
		limit   *int
		totalMB uint64
		needMB  uint64
	}{"default": {nil, 100_000, 512}, "small disk": {nil, 2000, 200}, "set": {&limit, 100_000, 300}} {
		g := newDiskGuard(t.TempDir(), tc.limit, log.NewLogger())
		g.space = func(dir string) (uint64, uint64, error) { asked = dir; return free * testMB, tc.totalMB * testMB, nil }
		free = tc.needMB + 10
		require.NoError(t, g.CheckCopy("/snapshots", 10*testMB), name)
		require.Equal(t, "/snapshots", asked, name)
		err := g.CheckCopy("/snapshots", 10*testMB+1)
		require.ErrorIs(t, err, ErrDiskSpace, name)
		require.ErrorContains(t, err, fmt.Sprintf("less than %d MB free on the disk of /snapshots", tc.needMB), name)

		freeFiles = 9_999
		require.ErrorContains(t, g.CheckCopy("/snapshots", 0), "room for only 9999 more files", name)
		limited = false
		require.NoError(t, g.CheckCopy("/snapshots", 0), name)
		freeFiles, limited = 20_000, true
	}
	g := newDiskGuard(t.TempDir(), nil, log.NewLogger())
	g.space = func(string) (uint64, uint64, error) { return 0, 0, errors.New("unreadable") }
	require.NoError(t, g.CheckCopy("/snapshots", testMB))
}

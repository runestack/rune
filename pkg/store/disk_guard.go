package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
)

// DefaultMinFreeDiskMB is the free space below which nothing new is accepted.
//
// Writes stop altogether at half of it. Badger needs that room after the last
// write: it flushes 64 MB at a time and merges files by writing new ones
// first. In load tests JSON never needed more than 50 MB of it. Data that
// doesn't compress, written by the hundreds of MB, rarely needed even more than
// 384, so no limit makes a crash impossible.
const DefaultMinFreeDiskMB = 512

// defaultMinFree is a tenth of a disk smaller than 5 GB, but always leaves
// the 80 MB that JSON needs.
func defaultMinFree(total uint64) uint64 {
	return min(DefaultMinFreeDiskMB<<20, max(160<<20, total/10))
}

// Both are replaced in tests.
var (
	diskSpace = readDiskSpace
	diskFiles = readDiskFiles
)

const (
	howToFreeSpace = "free some space on the server: `docker system df` shows what Docker uses, " +
		"and `docker image prune` removes leftover images"
	howToSetLimit = "min_free_disk_mb at the top of the runefile sets the limit"
)

// ErrDiskSpace is wrapped by every refusal of the disk guard.
var ErrDiskSpace = errors.New("not enough disk space")

const diskPollInterval = 5 * time.Second

// diskWaitInterval is how often a waiting write looks at the free space again.
var diskWaitInterval = time.Second

type waitForDiskKey struct{}

// WaitForDisk returns a context whose writes wait for free space instead of
// being refused. It is for background work that has no caller to report to: a
// controller that has just started a container or created a disk must not lose
// the record of it. Never use it where runed starts, or a full disk would keep
// it from coming up, nor while holding a lock that others need.
//
// The wait ends with ctx, and also with stop if that isn't nil: some writes
// use context.WithoutCancel, and they must not keep runed from stopping.
func WaitForDisk(ctx context.Context, stop <-chan struct{}) context.Context {
	return context.WithValue(ctx, waitForDiskKey{}, stop)
}

// RefuseWhenFull undoes WaitForDisk: writes with the returned context are
// refused when there isn't room. It is for writes under a lock that others
// need, after a wait for space before taking it.
func RefuseWhenFull(ctx context.Context) context.Context {
	return context.WithValue(ctx, waitForDiskKey{}, nil)
}

// WithCancelWaitingForDisk is context.WithCancel for a controller whose writes
// wait for free space. Its cancel ends every wait.
func WithCancelWaitingForDisk(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	return WaitForDisk(ctx, ctx.Done()), cancel
}

type smallWritesKey struct{}

// minFreeForStore is what Badger needs for JSON at most, with a margin: the
// load tests never saw more than 50 MB.
const minFreeForStore = 80 << 20

// SmallWrites returns a context whose writes go on until half of the space is
// left at which all others stop, but never below what Badger needs. It is for
// the few small records without which nobody could look at a server whose disk
// is full, such as a renewed login.
func SmallWrites(ctx context.Context) context.Context {
	return context.WithValue(ctx, smallWritesKey{}, true)
}

// DiskLevel is how close the store's disk is to being full.
type DiskLevel int32

const (
	DiskOK     DiskLevel = iota
	DiskLow              // warn only
	DiskNoAdd            // refuse what adds something
	DiskNoSave           // refuse every write
)

// DiskGuard refuses writes while the store's disk is nearly full. Badger
// writes to memory-mapped files, so on a full disk a write is no error but a
// signal that kills the process.
//
// It refuses in two steps: first whatever adds something, then every write.
// In between, deletions still work, so people can free space with Rune itself.
//
// A nil guard allows everything.
type DiskGuard struct {
	path   string
	logger log.Logger
	space  func(path string) (free, total uint64, err error)
	minAdd uint64 // below this, CheckAdd refuses
	minAll uint64 // below this, CheckWrite refuses
	warn   uint64
	// minFree is minAdd for a disk of that size.
	minFree func(total uint64) uint64

	active    atomic.Bool
	level     atomic.Int32
	stop      chan struct{}
	done      sync.WaitGroup
	startOnce sync.Once
	stopOnce  sync.Once
}

// newDiskGuard returns the guard for the disk that holds path. minFreeMB nil
// means the default. The guard is nil if minFreeMB is 0 or less, or the free
// space can't be read.
func newDiskGuard(path string, minFreeMB *int, logger log.Logger) *DiskGuard {
	if minFreeMB != nil && *minFreeMB <= 0 {
		return nil
	}
	g := &DiskGuard{path: path, logger: logger, space: diskSpace, stop: make(chan struct{})}
	_, total, err := g.space(path)
	if err != nil {
		logger.Warn("Cannot read the free disk space; runed won't stop writing when the disk is nearly full",
			log.Str("path", path), log.Err(err))
		return nil
	}
	g.minFree = defaultMinFree
	if minFreeMB != nil {
		g.minFree = func(uint64) uint64 { return uint64(*minFreeMB) << 20 } //nolint:gosec // positive, checked above
	}
	minFree := g.minFree(total)
	g.minAdd, g.minAll, g.warn = minFree, minFree/2, 2*minFree
	return g
}

// minFreeToOpen is what opening the store and starting runed write at least.
const minFreeToOpen = 1 << 20

// checkDiskForOpen replaces the crash of a store that is opened on a full disk
// with an error. It is no limit to stay above: the ingress, DNS and service
// addresses need runed, so it starts whenever it can.
func checkDiskForOpen(path string, minFreeMB *int, logger log.Logger) error {
	if minFreeMB != nil && *minFreeMB <= 0 {
		return nil
	}
	free, _, err := diskSpace(path)
	if err != nil {
		return nil
	}
	if free < minFreeToOpen {
		return fmt.Errorf("%w: the disk of %s is full; %s", ErrDiskSpace, path, howToFreeSpace)
	}
	// Opening writes what is only in Badger's logs to new files. Compressed,
	// so it may well fit, and refusing would be worse than trying.
	var pending uint64
	logs, _ := filepath.Glob(filepath.Join(path, "*.mem"))
	for _, f := range logs {
		pending += allocated(f)
	}
	if free < pending {
		logger.Warn("The disk may be too full to open the store. If runed crashes now, that is why: "+howToFreeSpace,
			log.Str("path", path), log.Int64("free_mb", int64(free>>20)), log.Int64("needed_mb", int64(pending>>20))) //nolint:gosec // far below the limit
	}
	return nil
}

// Start turns the guard on. Until then it allows everything: the few records
// runed writes while starting must not keep it from starting.
func (g *DiskGuard) Start() {
	if g == nil {
		return
	}
	g.startOnce.Do(func() {
		g.active.Store(true)
		g.poll()
		g.done.Add(1)
		go func() {
			defer g.done.Done()
			t := time.NewTicker(diskPollInterval)
			defer t.Stop()
			for {
				select {
				case <-g.stop:
					return
				case <-t.C:
					g.poll()
				}
			}
		}()
	})
}

// Stop ends the polling.
func (g *DiskGuard) Stop() {
	if g == nil {
		return
	}
	g.stopOnce.Do(func() { close(g.stop) })
	g.done.Wait()
}

// CheckAdd refuses what adds something or makes it bigger.
func (g *DiskGuard) CheckAdd() error {
	free, ok := g.free()
	if !ok || free >= g.minAdd {
		return nil
	}
	if free < g.minAll {
		return g.refuseAll(free)
	}
	return fmt.Errorf("%w: %d MB free on the disk of %s, and creating or changing something needs %d MB. "+
		"Delete something you don't need, or %s. %s",
		ErrDiskSpace, free>>20, g.path, g.minAdd>>20, howToFreeSpace, howToSetLimit)
}

// minFreeFiles is how many files a disk must still have room for, at most a
// twentieth of what it can hold. Many small files use those up before the bytes.
const minFreeFiles = 10_000

// CheckCopy refuses to write bytes more to the disk of dir if that would leave
// less than CheckAdd needs. dir can also be on another disk than the store, which
// then has to keep as much free.
func (g *DiskGuard) CheckCopy(dir string, bytes int64) error {
	if g == nil {
		return nil
	}
	free, total, err := g.space(dir)
	if err != nil {
		return nil //nolint:nilerr // as in free
	}
	if need := g.minFree(total); free < need+uint64(max(bytes, 0)) { //nolint:gosec // never negative
		return fmt.Errorf("%w: it would leave less than %d MB free on the disk of %s. To go on, %s. %s",
			ErrDiskSpace, need>>20, dir, howToFreeSpace, howToSetLimit)
	}
	if free, total, ok := diskFiles(dir); ok && free < min(minFreeFiles, total/20) {
		return fmt.Errorf("%w: the disk of %s has room for only %d more files", ErrDiskSpace, dir, free)
	}
	return nil
}

// CheckWrite refuses every write to the store.
func (g *DiskGuard) CheckWrite() error { return g.checkWrite(context.Background()) }

func (g *DiskGuard) checkWrite(ctx context.Context) error {
	free, ok := g.free()
	if !ok || free >= g.minAll {
		return nil
	}
	if ctx.Value(smallWritesKey{}) != nil && free >= max(minFreeForStore, g.minAll/2) {
		return nil
	}
	return g.refuseAll(free)
}

// AwaitWrite is CheckWrite, except that it waits for free space if ctx comes
// from WaitForDisk, until the store closes.
func (g *DiskGuard) AwaitWrite(ctx context.Context) error {
	err := g.checkWrite(ctx)
	if err == nil {
		return nil
	}
	stop, wait := ctx.Value(waitForDiskKey{}).(<-chan struct{})
	if !wait {
		return err
	}
	t := time.NewTicker(diskWaitInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-stop:
			return errors.Join(err, context.Canceled)
		case <-g.stop:
			return err
		case <-t.C:
			if err = g.checkWrite(ctx); err == nil {
				return nil
			}
		}
	}
}

func (g *DiskGuard) refuseAll(free uint64) error {
	return fmt.Errorf("%w: %d MB free on the disk of %s, and runed writes nothing below %d MB. "+
		"To go on, %s. %s",
		ErrDiskSpace, free>>20, g.path, g.minAll>>20, howToFreeSpace, howToSetLimit)
}

// Warnings reports a disk that is filling up or full, for `rune status`.
func (g *DiskGuard) Warnings() []types.Warning {
	free, ok := g.free()
	if !ok {
		return nil
	}
	w := types.Warning{Action: howToFreeSpace + ". " + howToSetLimit}
	switch g.levelOf(free) {
	case DiskLow:
		w.Code, w.Message = "disk-low", fmt.Sprintf("the disk is filling up: %d MB free, and below %d MB nothing can be created or changed", free>>20, g.minAdd>>20)
	case DiskNoAdd:
		w.Code, w.Message = "disk-nearly-full", fmt.Sprintf("the disk is nearly full: %d MB free, and creating or changing something needs %d MB", free>>20, g.minAdd>>20)
	case DiskNoSave:
		w.Code, w.Error = "disk-full", true
		w.Message = fmt.Sprintf("the disk is full: %d MB free, and until there are %d MB nothing can be changed or deleted and no container is restarted", free>>20, g.minAll>>20)
	default:
		return nil
	}
	return []types.Warning{w}
}

// free reports ok=false if there is nothing to check against. A failed read
// counts as that: an unreadable disk must not stop the server.
func (g *DiskGuard) free() (bytes uint64, ok bool) {
	if g == nil || !g.active.Load() {
		return 0, false
	}
	free, _, err := g.space(g.path)
	return free, err == nil
}

func (g *DiskGuard) levelOf(free uint64) DiskLevel {
	switch {
	case free < g.minAll:
		return DiskNoSave
	case free < g.minAdd:
		return DiskNoAdd
	case free < g.warn:
		return DiskLow
	}
	return DiskOK
}

// poll logs when the level changes. Refused writes aren't logged one by one,
// so this is where the log says why they fail.
func (g *DiskGuard) poll() {
	free, ok := g.free()
	if !ok {
		return
	}
	old, level := DiskLevel(g.level.Load()), g.levelOf(free)
	// Leaving a level takes a tenth more than entering it, or free space
	// close to a limit would log at every poll.
	if level < old && g.levelOf(free-free/10) >= old {
		return
	}
	if level == old {
		return
	}
	g.level.Store(int32(level))
	fields := []log.Field{log.Str("path", g.path), log.Int64("free_mb", int64(free>>20))} //nolint:gosec // far below the limit
	switch level {
	case DiskOK:
		g.logger.Info("Enough disk space again", fields...)
	case DiskLow:
		g.logger.Warn("The disk is filling up", fields...)
	case DiskNoAdd:
		g.logger.Error("The disk is nearly full: creating and changing things is refused, deleting still works", fields...)
	case DiskNoSave:
		g.logger.Error("The disk is full: runed writes nothing and starts no containers until there is space", fields...)
	}
}

// DiskGuardOf returns the store's guard, or nil for a store without one.
func DiskGuardOf(s Store) *DiskGuard {
	if b, ok := s.(interface{ Disk() *DiskGuard }); ok {
		return b.Disk()
	}
	return nil
}

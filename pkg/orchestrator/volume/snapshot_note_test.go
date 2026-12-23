package volume

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// keptEvents has all events that are more than information.
type keptEvents struct {
	events.EventLog
	all chan types.Event
}

func (l keptEvents) Emit(_ context.Context, e types.Event) error {
	if e.Level != types.EventLevelInfo {
		l.all <- e
	}
	return nil
}

func TestRestore_ReportsTheSnapshotsNote(t *testing.T) {
	f := newRestoreFixture(t)
	log := keptEvents{all: make(chan types.Event, 9)}
	f.c.SetEventLog(log)
	f.create(types.ReclaimPolicyDelete, "")
	f.waitFor(types.VolumeStatusAvailable)
	require.Empty(t, log.all, "the snapshot has no note")

	var snap types.Snapshot
	require.NoError(t, f.st.UpdateFunc(f.ctx, types.ResourceTypeSnapshot, "default", "s1", &snap, func() error {
		snap.Reason, snap.Message = "OwnersNotKept", "owners aren't kept"
		return nil
	}))
	f.delete()
	require.Eventually(t, func() bool { _, err := os.Stat(f.row); return err != nil }, 5*time.Second, time.Millisecond)
	f.create(types.ReclaimPolicyDelete, "")
	f.waitFor(types.VolumeStatusAvailable)
	e := <-log.all
	require.Equal(t, types.EventLevelWarn, e.Level)
	require.Equal(t, "db", e.Name)
	require.Equal(t, "owners aren't kept", e.Message)
}

func TestReclaim_ReportsWhatItLeavesBehind(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete everything")
	}
	f := newRestoreFixture(t)
	log := keptEvents{all: make(chan types.Event, 9)}
	f.c.SetEventLog(log)
	f.create(types.ReclaimPolicyDelete, "")
	f.waitFor(types.VolumeStatusAvailable)
	dir := filepath.Dir(f.row)
	require.NoError(t, os.Chmod(dir, 0o500))    //nolint:gosec // a directory
	defer func() { _ = os.Chmod(dir, 0o700) }() //nolint:gosec // a directory
	f.delete()
	e := <-log.all
	require.Equal(t, "StorageLeftBehind", e.Reason)
	require.Equal(t, types.EventLevelError, e.Level)
	require.Contains(t, e.Message, "still there: "+dir)
	f.requireRow("old")
}

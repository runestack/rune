package volume

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// callsDriver records the volumes that it made or restored. Repeating a restore
// isn't safe with it, unless repeatable is set.
type callsDriver struct {
	retryTestDriver
	repeatable bool
	mu         sync.Mutex
	made       []string
}

func (d *callsDriver) Capabilities() driver.Capabilities {
	return driver.Capabilities{AccessModes: []types.AccessMode{types.AccessModeRWO}, Snapshots: true, RestoreRepeatable: d.repeatable}
}

func (d *callsDriver) DescribeDisk(opctx driver.OpContext) string {
	return "a disk named disk-" + opctx.Volume.Name + " in " + opctx.Parameters["zone"]
}

func (d *callsDriver) record(what, name string) (driver.VolumeHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.made = append(d.made, what+" "+name)
	return driver.VolumeHandle("disk-" + name), nil
}

func (d *callsDriver) Provision(_ context.Context, opctx driver.OpContext, _ driver.ProvisionRequest) (driver.VolumeHandle, error) {
	return d.record("provision", opctx.Volume.Name)
}

func (d *callsDriver) RestoreFromSnapshot(_ context.Context, opctx driver.OpContext, _ driver.RestoreRequest) (driver.VolumeHandle, error) {
	return d.record("restore", opctx.Volume.Name)
}

func (d *callsDriver) calls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string{}, d.made...)
}

type unfinishedFixture struct {
	t  *testing.T
	st *store.TestStore
	d  *callsDriver
}

func newUnfinishedFixture(t *testing.T, repeatable bool) *unfinishedFixture {
	f := &unfinishedFixture{t: t, st: store.NewTestStore(), d: &callsDriver{repeatable: repeatable}}
	f.d.name = uniqueRetryDriverName("unfinished")
	driver.Register(f.d.name, func(map[string]any) (driver.Driver, error) { return f.d, nil })
	putStorageClass(t, f.st, "sc", f.d.name)
	require.NoError(t, f.st.Create(context.Background(), types.ResourceTypeSnapshot, "default", "s1", &types.Snapshot{
		Name: "s1", Namespace: "default", Phase: types.SnapshotPhaseReady, Driver: f.d.name, Handle: "snap-1"}))
	return f
}

// left stores a volume as an earlier run of runed left it.
func (f *unfinishedFixture) left(name string, status types.VolumeStatus, reason string, restore bool) {
	f.t.Helper()
	vol := &types.Volume{ID: name, Name: name, Namespace: "default", StorageClassName: "sc", AccessMode: types.AccessModeRWO,
		ReclaimPolicy: types.ReclaimPolicyRetain, Status: status, StatusReason: reason, CreatedAt: time.Now().UTC()}
	if restore {
		vol.Parameters = map[string]string{types.RestoreFromSnapshotParam: "default/s1", "zone": "z1"}
	}
	require.NoError(f.t, f.st.Create(context.Background(), types.ResourceTypeVolume, "default", name, vol))
}

func (f *unfinishedFixture) start() *volumeController {
	f.t.Helper()
	c, err := NewController(Options{Store: f.st, Logger: log.NewTestLogger()})
	require.NoError(f.t, err)
	require.NoError(f.t, c.Start(context.Background()))
	f.t.Cleanup(func() { _ = c.Stop() })
	return c.(*volumeController)
}

func (f *unfinishedFixture) waitFor(name string, want types.VolumeStatus) *types.Volume {
	f.t.Helper()
	require.Eventually(f.t, func() bool { return loadVolume(f.t, f.st, "default", name).Status == want }, 5*time.Second, 5*time.Millisecond, name)
	return loadVolume(f.t, f.st, "default", name)
}

func TestStart_GoesOnWithUnfinishedVolumes(t *testing.T) {
	f := newUnfinishedFixture(t, false)
	f.left("new", "", "", false)
	f.left("pending", types.VolumeStatusPending, "", false)
	f.left("provisioning", types.VolumeStatusProvisioning, "", false)
	f.left("retrying", types.VolumeStatusFailed, types.VolumeReasonProvisionFailedWillRetry, false)
	done := map[string]types.VolumeStatus{"available": types.VolumeStatusAvailable, "bound": types.VolumeStatusBound,
		"released": types.VolumeStatusReleased, "stalled": types.VolumeStatusStalled, "failed": types.VolumeStatusFailed}
	for name, status := range done {
		f.left(name, status, "InvalidSize", false)
	}
	f.start()
	for _, name := range []string{"new", "pending", "provisioning", "retrying"} {
		v := f.waitFor(name, types.VolumeStatusAvailable)
		require.Equal(t, "disk-"+name, v.Handle)
		require.Empty(t, v.StatusReason)
	}
	require.ElementsMatch(t, []string{"provision new", "provision pending", "provision provisioning", "provision retrying"}, f.d.calls())
	for name, status := range done {
		require.Equal(t, status, loadVolume(t, f.st, "default", name).Status, name)
	}
}

// Repeating a restore that was cut off can make a second disk, so that is left
// to someone who can look for the first.
func TestStart_DoesNotRepeatARestoreBlindly(t *testing.T) {
	f := newUnfinishedFixture(t, false)
	f.left("asked", types.VolumeStatusPending, "", true)
	f.left("cut-off", types.VolumeStatusProvisioning, "", true)
	f.left("retrying", types.VolumeStatusFailed, types.VolumeReasonProvisionFailedWillRetry, true)
	f.start()
	f.waitFor("asked", types.VolumeStatusAvailable)
	for _, name := range []string{"cut-off", "retrying"} {
		require.Eventually(t, func() bool {
			return loadVolume(t, f.st, "default", name).StatusReason == types.VolumeReasonRestoreInterrupted
		}, 5*time.Second, 5*time.Millisecond, name)
		v := loadVolume(t, f.st, "default", name)
		require.Equal(t, types.VolumeStatusFailed, v.Status)
		require.Equal(t, fmt.Sprintf("the restore of snapshot default/s1 was interrupted. "+
			"The cloud provider may already have a disk from that attempt: a disk named disk-%s in z1. "+
			"The restore can't use it, so delete it there first, but only if it was created after %s: "+
			"an older one isn't from this restore and may have data that you need. "+
			"Then run `rune volume retry-provision %s -n default`", name, v.CreatedAt.Format("2006-01-02 15:04:05 UTC"), name), v.Message)
	}
	require.Equal(t, []string{"restore asked"}, f.d.calls())

	// As the message says; retry-provision sets it to Pending.
	v := loadVolume(t, f.st, "default", "cut-off")
	v.Status = types.VolumeStatusPending
	require.NoError(t, f.st.Update(context.Background(), types.ResourceTypeVolume, "default", "cut-off", v))
	f.waitFor("cut-off", types.VolumeStatusAvailable)
}

// Someone changes the volume before runed gets to it, so the watch reports it.
func TestStart_DoesNotRepeatARestoreOfAChangedVolume(t *testing.T) {
	for range 50 {
		f := newUnfinishedFixture(t, false)
		f.left("cut-off", types.VolumeStatusProvisioning, "", true)
		c := f.start()
		var v types.Volume
		require.NoError(t, f.st.UpdateFunc(context.Background(), types.ResourceTypeVolume, "default", "cut-off", &v, func() error {
			v.Labels = map[string]string{"team": "db"}
			return nil
		}))
		require.Eventually(t, func() bool {
			return loadVolume(t, f.st, "default", "cut-off").StatusReason == types.VolumeReasonRestoreInterrupted
		}, 5*time.Second, time.Millisecond)
		require.NoError(t, c.Stop())
		require.Empty(t, f.d.calls())
		require.Equal(t, "db", loadVolume(t, f.st, "default", "cut-off").Labels["team"])
	}
}

// The same without the race: only the watch sees the volume.
func TestHandle_DoesNotRepeatARestore(t *testing.T) {
	f := newUnfinishedFixture(t, false)
	c := f.start()
	f.left("cut-off", types.VolumeStatusProvisioning, "", true)
	require.Eventually(t, func() bool {
		return loadVolume(t, f.st, "default", "cut-off").StatusReason == types.VolumeReasonRestoreInterrupted
	}, 5*time.Second, time.Millisecond)
	f.left("new", types.VolumeStatusProvisioning, "", false)
	f.waitFor("new", types.VolumeStatusAvailable)
	require.NoError(t, c.Stop())
	require.Equal(t, []string{"provision new"}, f.d.calls())
}

func TestStart_RepeatsARestoreIfTheDriverCan(t *testing.T) {
	f := newUnfinishedFixture(t, true)
	f.left("cut-off", types.VolumeStatusProvisioning, "", true)
	f.start()
	f.waitFor("cut-off", types.VolumeStatusAvailable)
	require.Equal(t, []string{"restore cut-off"}, f.d.calls())
}

func TestStart_FinishesALocalRestore(t *testing.T) {
	f := newRestoreFixture(t)
	require.NoError(t, f.c.Stop())
	f.create(types.ReclaimPolicyRetain, "")
	v := loadVolume(t, f.st, "default", "db")
	v.Status = types.VolumeStatusProvisioning
	require.NoError(t, f.st.Update(f.ctx, types.ResourceTypeVolume, "default", "db", v))
	c, err := NewController(Options{Store: f.st, Logger: f.log})
	require.NoError(t, err)
	require.NoError(t, c.Start(f.ctx))
	t.Cleanup(func() { _ = c.Stop() })
	f.waitFor(types.VolumeStatusAvailable)
	f.requireRow("old")
	require.NoDirExists(t, filepath.Join(filepath.Dir(filepath.Dir(f.row)), ".restores", "db", "data"))
}

// A volume that was changed after the start is handled for that change. If that
// attempt failed, its backoff counts.
func TestTakeUp_LeavesAVolumeThatWasChangedSince(t *testing.T) {
	f := newUnfinishedFixture(t, false)
	c := f.start()
	f.left("db", types.VolumeStatusFailed, types.VolumeReasonProvisionFailedWillRetry, false)
	timer := &retryTimer{time.NewTimer(time.Hour)}
	c.retryMu.Lock()
	c.retryTimers["default/db"] = timer
	c.retryMu.Unlock()
	c.takeUp(context.Background(), volumeRef{ns: "default", name: "db"})
	require.Empty(t, f.d.calls())
	c.takeUp(context.Background(), volumeRef{ns: "default", name: "gone"})
	f.left("done", types.VolumeStatusBound, "", false)
	c.takeUp(context.Background(), volumeRef{ns: "default", name: "done"})
	require.Empty(t, f.d.calls())
	c.clearRetry("default/db")
	c.takeUp(context.Background(), volumeRef{ns: "default", name: "db"})
	require.Equal(t, []string{"provision db"}, f.d.calls())
}

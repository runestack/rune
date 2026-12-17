package volume

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver/local"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Storage that outlives its volume's record may hold half an initialization.
// Only the next volume on that storage may learn of it, and only if no service
// can have written there since.
func TestUnfinishedInit_OutlivesTheRecord(t *testing.T) {
	half := map[string]types.VolumeInit{"default/db": {Dirs: map[string]types.DirInit{".": {StepsDone: []string{"format"}}}}}
	ctx := context.Background()
	setup := func(t *testing.T) (*store.TestStore, func(name string, init map[string]types.VolumeInit) *types.Volume) {
		_, _, ts, _, _ := setupVolumeController(t)
		putStorageClass(t, ts, "sc", local.DriverNameLocal)
		return ts, func(name string, init map[string]types.VolumeInit) *types.Volume {
			require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", name, &types.Volume{
				ID: name, Name: name, Namespace: "default", StorageClassName: "sc", AccessMode: types.AccessModeRWO,
				ReclaimPolicy: types.ReclaimPolicyRetain, Status: types.VolumeStatusPending}))
			require.Eventually(t, func() bool {
				return loadVolume(t, ts, "default", name).Status == types.VolumeStatusAvailable
			}, 5*time.Second, 5*time.Millisecond)
			v := loadVolume(t, ts, "default", name)
			if init != nil {
				v.Initializing = init
				require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", name, v))
			}
			return v
		}
	}
	remove := func(t *testing.T, ts *store.TestStore, name string) {
		require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, "default", name))
	}
	kept := func(ts *store.TestStore) int {
		var all []unfinishedInit
		_ = ts.ListAll(ctx, types.ResourceTypeVolumeInit, &all)
		return len(all)
	}
	t.Run("the next volume takes it over", func(t *testing.T) {
		ts, add := setup(t)
		add("data", half)
		remove(t, ts, "data")
		assert.Empty(t, add("other", nil).Initializing)
		assert.Equal(t, half, add("data", nil).Initializing)
		assert.Zero(t, kept(ts), "a service may write there from now on")

		// Its service has run since.
		v := loadVolume(t, ts, "default", "data")
		v.Initializing = nil
		require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
		remove(t, ts, "data")
		assert.Empty(t, add("data", nil).Initializing)
	})
	t.Run("not if the storage was used meanwhile", func(t *testing.T) {
		ts := store.NewTestStore()
		c := &volumeController{store: ts, logger: log.NewLogger()}
		a := &types.Volume{ID: "a", Name: "a", Namespace: "default", Handle: "/srv/x", Initializing: half}
		b := &types.Volume{ID: "a", Name: "a", Namespace: "other", Handle: "/srv/x"}
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "other", "a", b))
		c.keepUnfinishedInit(ctx, a)
		assert.Zero(t, kept(ts), "another volume is on it")

		require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, "other", "a"))
		c.keepUnfinishedInit(ctx, a)
		require.Equal(t, 1, kept(ts))
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "other", "a", b))
		got, err := c.takeUnfinishedInit(ctx, a)
		require.NoError(t, err)
		assert.Empty(t, got, "another volume is on it")

		require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, "other", "a"))
		c.keepUnfinishedInit(ctx, a)
		c.keepUnfinishedInit(ctx, b)
		assert.Zero(t, kept(ts), "a service ran on it")
	})
}

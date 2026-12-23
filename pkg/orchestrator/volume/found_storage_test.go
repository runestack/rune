package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/storage/driver/local"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

type foundEvents struct {
	events.EventLog
	mu   sync.Mutex
	seen map[string]string // the volume's last event
}

func (l *foundEvents) Emit(_ context.Context, e types.Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen[e.Name] = e.Reason
	return nil
}

func (l *foundEvents) last(name string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[name]
}

// Storage without a record was left on purpose: by its policy, or with
// --abandon-storage. A volume that finds it must not destroy it if its cast fails.
func TestVolumeController_KeepsStorageItFinds(t *testing.T) {
	ctx, _, st, c, root := setupVolumeController(t)
	log := &foundEvents{seen: map[string]string{}}
	c.SetEventLog(log)
	putStorageClass(t, st, "sc-1", local.DriverNameLocal)
	release := &types.OwnedBy{Release: "app", Namespace: "default"}
	for name, tc := range map[string]struct {
		vol   types.Volume
		empty bool
		want  *types.VolumeKept // without Since
	}{
		"from-template":     {vol: types.Volume{OwnerService: "default/db", ReclaimPolicy: types.ReclaimPolicyDelete}, want: &types.VolumeKept{Leftover: true, Found: true, ReclaimPolicy: types.ReclaimPolicyRetain}},
		"declared":          {vol: types.Volume{OwnedBy: release, ReclaimPolicy: types.ReclaimPolicyDelete}, want: &types.VolumeKept{Leftover: true, Found: true, ReclaimPolicy: types.ReclaimPolicyDelete}},
		"declared-template": {vol: types.Volume{OwnedBy: release, OwnerService: "default/db", ReclaimPolicy: types.ReclaimPolicyDelete}, want: &types.VolumeKept{Leftover: true, Found: true, ReclaimPolicy: types.ReclaimPolicyDelete}},
		"stays-anyway":      {vol: types.Volume{OwnerService: "default/db", ReclaimPolicy: types.ReclaimPolicyRetain}},
		"stays-by-default":  {vol: types.Volume{OwnerService: "default/db"}},
		"new":               {vol: types.Volume{OwnerService: "default/db", ReclaimPolicy: types.ReclaimPolicyDelete}, empty: true},
		"marked-before": {vol: types.Volume{OwnerService: "default/db", ReclaimPolicy: types.ReclaimPolicyRetain, Kept: &types.VolumeKept{ReclaimPolicy: types.ReclaimPolicyDelete}},
			want: &types.VolumeKept{ReclaimPolicy: types.ReclaimPolicyRetain}},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(root, "default", name, "db")
			if !tc.empty {
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
				require.NoError(t, os.WriteFile(file, nil, 0o600))
			}
			v := tc.vol
			v.ID, v.Name, v.Namespace, v.StorageClassName = name, name, "default", "sc-1"
			v.Size, v.AccessMode, v.Status = "1Mi", types.AccessModeRWO, types.VolumeStatusPending
			require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", name, &v))
			waitFor(t, 2*time.Second, func() error {
				if got := loadVolume(t, st, "default", name); got.Status != types.VolumeStatusAvailable {
					return errors.New("not yet available")
				}
				return nil
			})
			got := loadVolume(t, st, "default", name)
			if tc.want == nil {
				require.Nil(t, got.Kept)
				require.Equal(t, tc.vol.ReclaimPolicy, got.ReclaimPolicy)
				require.NotEqual(t, "ExistingStorageFound", log.last(name))
				return
			}
			require.NotNil(t, got.Kept)
			waitFor(t, 2*time.Second, func() error {
				if reason := log.last(name); reason != "ExistingStorageFound" {
					return errors.New("last event: " + reason)
				}
				return nil
			})
			got.Kept.Since = time.Time{}
			require.Equal(t, tc.want, got.Kept)
			require.Equal(t, types.ReclaimPolicyRetain, got.ReclaimPolicy)
		})
	}
}

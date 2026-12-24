package volume

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/storage/driver/local"
	"github.com/runestack/rune/pkg/types"
)

// People who may not read secrets can read a volume.
func TestVolumeController_LeavesSecretsOutOfTheMessage(t *testing.T) {
	ctx, _, ts, _ := setupVolumeControllerWithOptions(t, Options{
		DriverConfigs:        map[string]map[string]any{local.DriverNameLocalHost: {"hostPathAllowlist": []any{t.TempDir()}}},
		SecretLookup:         func(context.Context, string, string, string) (string, error) { return "hunter2-value", nil },
		MaxProvisionAttempts: 2,
		ProvisionBaseBackoff: time.Millisecond,
	})
	putStorageClass(t, ts, "host", local.DriverNameLocalHost)
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "v-1", Name: "data", Namespace: "default", StorageClassName: "host", Size: "1Mi",
		AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyRetain, Status: types.VolumeStatusPending,
		Parameters: map[string]string{"hostPath": "secret:s.default.rune/pw"},
	}))
	waitFor(t, 5*time.Second, func() error {
		got := loadVolume(t, ts, "default", "data")
		stored, err := json.Marshal(got)
		require.NoError(t, err)
		require.NotContains(t, string(stored), "hunter2")
		if got.Status != types.VolumeStatusStalled {
			return errors.New("still " + string(got.Status) + ": " + got.Message)
		}
		return nil
	})
	assert.Contains(t, loadVolume(t, ts, "default", "data").Message, `"[secret:s.default.rune/pw]" is not in hostPathAllowlist`)
}

package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestEnrichVolumesUsage_KeepsTheSizeIfUsageIsUnknown(t *testing.T) {
	root := t.TempDir()
	svc, _ := newVolumeTestServiceWithClasses(t, []*types.StorageClass{{Name: "disk", Driver: "local"}},
		map[string]map[string]any{"local": {"localVolumeRoot": root}})
	known, unknown := filepath.Join(root, "default", "known"), filepath.Join(root, "default", "gone")
	require.NoError(t, os.MkdirAll(known, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(known, "file"), []byte("12345"), 0o600))
	volume := func(handle string) *types.Volume {
		return &types.Volume{Name: filepath.Base(handle), Namespace: "default", StorageClassName: "disk", Size: "1Gi", Handle: handle}
	}
	vols := []*types.Volume{volume(known), volume(unknown)}
	svc.enrichVolumesUsage(context.Background(), vols)
	require.Equal(t, uint64(5), vols[0].UsedBytes)
	require.Zero(t, vols[1].UsedBytes)
	for _, v := range vols {
		require.Equal(t, uint64(1<<30), v.CapacityBytes, v.Name)
	}
}

package startup

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/stretchr/testify/require"
)

func dirMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestPrivateDir(t *testing.T) {
	logger := log.NewTestLogger()
	fresh := filepath.Join(t.TempDir(), "fresh")
	require.NoError(t, privateDir(logger, fresh))
	require.Equal(t, os.FileMode(0o700), dirMode(t, fresh))

	for was, want := range map[os.FileMode]os.FileMode{0o755: 0o700, 0o750: 0o700, 0o700: 0o700, 0o500: 0o500, 0o555: 0o500} {
		dir := filepath.Join(t.TempDir(), "old")
		require.NoError(t, os.Mkdir(dir, 0o700))
		require.NoError(t, os.Chmod(dir, was)) //nolint:gosec // the wide mode under test
		require.NoError(t, privateDir(logger, dir))
		require.Equal(t, want, dirMode(t, dir), "was %04o", was)
	}
}

// runed may need the permissions that let it into somebody else's directory.
func TestCloseToOthers_LeavesAnotherOwnersDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o770)) //nolint:gosec // the wide mode under test
	require.NoError(t, closeToOthers(log.NewTestLogger(), dir, os.Geteuid()+1))
	require.Equal(t, os.FileMode(0o770), dirMode(t, dir))
}

func TestObserveStore_StartsWithoutItsDirectory(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dataDir, "not-mounted"), filepath.Join(dataDir, "observe")))
	_, err := buildObserveStore(config.Default(), dataDir, nil, log.NewTestLogger())
	require.NoError(t, err)
}

func TestStoredDataIsPrivate(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, os.Chmod(dataDir, 0o755)) //nolint:gosec // as the installer leaves it
	cfg := config.Default()

	st, storeDir, err := openStateStore(log.NewTestLogger(), cfg, dataDir, &store.SecretKeyGate{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.Equal(t, os.FileMode(0o700), dirMode(t, storeDir))

	logs, err := buildObserveStore(cfg, dataDir, nil, log.NewTestLogger())
	require.NoError(t, err)
	if c, ok := logs.(interface{ Close() error }); ok {
		t.Cleanup(func() { _ = c.Close() })
	}
	require.Equal(t, os.FileMode(0o700), dirMode(t, filepath.Join(dataDir, "observe")))

	require.Equal(t, os.FileMode(0o755), dirMode(t, dataDir), "volumes under it may belong to other users")
}

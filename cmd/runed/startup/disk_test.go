package startup

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/internal/agent"
	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/api/server"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/observe"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// runed starts on a disk that is too full to write to, and only then stops
// writing. The limit here is higher than what any disk has free.
func TestStartup_TurnsTheDiskGuardOn(t *testing.T) {
	logger := log.NewTestLogger()
	limit := 1 << 40
	st, _, err := openStateStore(logger, &config.Config{MinFreeDiskMB: &limit}, t.TempDir(), nil)
	require.NoError(t, err)
	b := &boot{
		ctx: t.Context(), logger: logger, identity: agent.Identity{NodeID: "node-a"}, closers: &closerStack{},
		flags: &Flags{DevMode: true, DataDir: t.TempDir(), ClusterCIDR: "10.213.0.0/16", GRPCAddr: "127.0.0.1:0"},
	}
	cfg := &config.Config{}
	cfg.Observability.Enabled = true
	cp := mustPrepareControlPlane(b, &controlPlane{store: st, cfg: cfg})
	defer func() { b.closers.closeAll(logger); _ = st.Close() }()
	require.NoError(t, cp.events.SaveCursor(b.ctx, "c", 1), "runed could not start")

	// The real orchestrator would look after the containers on this machine.
	cp.api, err = server.New(server.WithStore(st), server.WithLogger(logger), server.WithGRPCAddr("127.0.0.1:0"),
		server.WithOrchestrator(orchestrator.NewFakeOrchestrator()))
	require.NoError(t, err)
	mustStartControlPlane(b, cp, wiring.Node{})
	defer func() { _ = cp.api.Stop() }()

	require.ErrorIs(t, st.Create(b.ctx, types.ResourceTypeNamespace, "system", "a", &types.Namespace{Name: "a"}), store.ErrDiskSpace)
	require.ErrorIs(t, cp.events.SaveCursor(b.ctx, "c", 1), store.ErrDiskSpace)
	logs := func() (bytes int64) {
		files, _ := filepath.Glob(filepath.Join(b.flags.DataDir, "observe", "*"))
		require.NotEmpty(t, files)
		for _, f := range files {
			fi, err := os.Stat(f)
			require.NoError(t, err)
			bytes += fi.Size()
		}
		return bytes
	}
	before := logs()
	require.NoError(t, cp.observe.Write(b.ctx, []observe.LogRecord{{Line: "x"}}))
	require.NoError(t, cp.observe.(io.Closer).Close()) // flushes
	require.Equal(t, before, logs())
	_, err = cp.vip.Allocate(b.ctx, "web")
	require.ErrorIs(t, err, store.ErrDiskSpace)
}

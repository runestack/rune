package startup

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/server"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/types"
)

// What the master key check finds when runed starts is what `rune status` asks
// for later: the same store, opened the same way, behind the real API.
func TestStartup_WarnsAboutTheMasterKey(t *testing.T) {
	missing := func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) }
	key := func(b byte) func(*testing.T, string) {
		return func(t *testing.T, path string) { writeKeyFile(t, path, b) }
	}
	damaged := map[string]any{"namespace": "team-x", "name": "broken-record", "version": "not-an-int"}

	for name, tc := range map[string]struct {
		setKey  func(t *testing.T, path string)
		secrets map[string]byte // name -> the key it was written with
		damaged bool
		want    []*generated.HealthWarning
	}{
		"missing": {setKey: missing, secrets: map[string]byte{"db-pass": 0xA}, want: []*generated.HealthWarning{{
			Code: "secrets-blocked", Status: generated.HealthStatus_HEALTH_STATUS_UNHEALTHY,
			Message: "the secret master key is missing; secret reads and writes are blocked",
			Action:  "Restore the key and restart runed; its log says where it belongs",
		}}},
		"wrong": {setKey: key(0xB), secrets: map[string]byte{"db-pass": 0xA}, want: []*generated.HealthWarning{{
			Code: "secrets-blocked", Status: generated.HealthStatus_HEALTH_STATUS_UNHEALTHY,
			Message: "the secret master key doesn't fit the stored secrets; reads and writes are blocked",
			Action:  "Restore the correct key and restart runed",
		}}},
		"opens only some": {setKey: key(0xA), secrets: map[string]byte{"db-pass": 0xA, "api-token": 0xB, "smtp-pass": 0xB}, damaged: true, want: []*generated.HealthWarning{{
			Code: "secrets-unreadable", Status: generated.HealthStatus_HEALTH_STATUS_DEGRADED,
			Message: "2 of the stored secrets couldn't be read with the master key when runed started",
			Action:  "runed's log names them. Cast each one again, replace it with `rune secret update`, or delete it. They are counted again when runed restarts",
		}}},
		"usable":     {setKey: key(0xA), secrets: map[string]byte{"db-pass": 0xA}},
		"no secrets": {setKey: missing},
	} {
		t.Run(name, func(t *testing.T) {
			got := warningsAfterStart(t, tc.setKey, func(cp *controlPlane) {
				for name, b := range tc.secrets {
					seedSecret(t, cp.store, keyBytes(b), "team-x", name)
				}
				if tc.damaged {
					require.NoError(t, cp.store.Create(t.Context(), types.ResourceTypeSecret, "team-x", "broken-record", damaged))
				}
			})
			require.Len(t, got, len(tc.want))
			for i, w := range tc.want {
				require.Equal(t, w.Code, got[i].Code)
				require.Equal(t, w.Status, got[i].Status)
				require.Equal(t, w.Message, got[i].Message)
				require.Equal(t, w.Action, got[i].Action)
			}
		})
	}
}

// warningsAfterStart fills a data directory, sets its key file, and returns
// what the API of a runed that starts on it answers.
func warningsAfterStart(t *testing.T, setKey func(*testing.T, string), fill func(*controlPlane)) []*generated.HealthWarning {
	t.Helper()
	logger := log.NewTestLogger()
	dir := t.TempDir()
	runefile := filepath.Join(dir, "runefile.yaml")
	require.NoError(t, os.WriteFile(runefile, []byte("data_dir: "+dir+"\n"), 0o600))
	open := func() (*controlPlane, func()) {
		b := &boot{ctx: t.Context(), logger: logger, runefile: runefile, closers: &closerStack{}, flags: &Flags{DataDir: dir}}
		return mustOpenStore(b), func() { b.closers.closeAll(logger) }
	}
	cp, closeStore := open()
	fill(cp)
	closeStore()
	setKey(t, filepath.Join(dir, "kek.b64"))

	cp, closeStore = open()
	defer closeStore()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())
	// The real orchestrator would look after the containers on this machine.
	api, err := server.New(server.WithStore(cp.store), server.WithLogger(logger), server.WithGRPCAddr(addr),
		server.WithOrchestrator(orchestrator.NewFakeOrchestrator()))
	require.NoError(t, err)
	require.NoError(t, api.Start(wiring.Node{}))
	defer func() { _ = api.Stop() }()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	resp, err := generated.NewHealthServiceClient(conn).GetHealth(context.Background(), &generated.GetHealthRequest{ComponentType: "warnings"})
	require.NoError(t, err)
	return resp.Warnings
}

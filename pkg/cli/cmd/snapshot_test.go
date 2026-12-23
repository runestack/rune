package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestPrintSnapshotNote(t *testing.T) {
	var out bytes.Buffer
	get := func(s *types.Snapshot, err error) func(string, string) (*types.Snapshot, error) {
		return func(namespace, name string) (*types.Snapshot, error) {
			require.Equal(t, "shop/nightly", namespace+"/"+name)
			return s, err
		}
	}
	printSnapshotNote(&out, get(nil, errors.New("not allowed")), "shop", "nightly")
	printSnapshotNote(&out, get(&types.Snapshot{}, nil), "shop", "nightly")
	require.Empty(t, out.String())
	printSnapshotNote(&out, get(&types.Snapshot{Message: "owners aren't kept"}, nil), "shop", "nightly")
	require.Contains(t, out.String(), "owners aren't kept")
}

// notedSnapshots restores every snapshot, and has a note on shop/nightly.
type notedSnapshots struct {
	generated.UnimplementedSnapshotServiceServer
}

func (notedSnapshots) RestoreVolume(_ context.Context, req *generated.RestoreVolumeRequest) (*generated.VolumeResponse, error) {
	return &generated.VolumeResponse{Volume: &generated.Volume{Name: req.TargetVolumeName, Namespace: req.TargetNamespace}}, nil
}

func (notedSnapshots) GetSnapshot(_ context.Context, req *generated.GetSnapshotRequest) (*generated.SnapshotResponse, error) {
	if req.Namespace+"/"+req.Name != "shop/nightly" {
		return nil, errors.New("another snapshot")
	}
	return &generated.SnapshotResponse{Snapshot: &generated.Snapshot{Name: req.Name, Namespace: req.Namespace, Message: "owners aren't kept"}}, nil
}

func TestRestoreCommands_PrintTheSnapshotsNote(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterSnapshotServiceServer(srv, notedSnapshots{})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	config := filepath.Join(t.TempDir(), "cli.yaml")
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, "current-context: default\ncontexts:\n  default:\n    server: %s\n", lis.Addr()), 0o600))
	t.Setenv("RUNE_CLI_CONFIG", config)

	for name, tc := range map[string]struct {
		cmd  *cobra.Command
		args []string
	}{
		"snapshot restore": {newSnapshotRestoreCmd(), []string{"nightly", "--as", "db", "-n", "shop"}},
		"volume restore":   {newVolumeRestoreCmd(), []string{"db", "--from-snapshot", "nightly", "--snapshot-namespace", "shop", "-n", "other"}},
	} {
		tc.cmd.SetArgs(tc.args)
		out := captureStdout(t, func() { require.NoError(t, tc.cmd.Execute(), name) })
		require.Contains(t, out, "owners aren't kept", name)
	}
}

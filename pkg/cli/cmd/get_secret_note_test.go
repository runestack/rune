package cmd

import (
	"context"
	"io"
	"net"
	"os"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

type lockReasonSecretServer struct {
	generated.UnimplementedSecretServiceServer
	resp *generated.ListSecretsResponse
}

func (s *lockReasonSecretServer) ListSecrets(context.Context, *generated.ListSecretsRequest) (*generated.ListSecretsResponse, error) {
	return s.resp, nil
}

// handleSecretGet's list path must surface the server's lock reason (why the
// listed secrets can't be read) on stderr — the printSecretListNote call. The
// helper's formatting is tested elsewhere; this covers the call being wired to
// the reason the server returns, so dropping it or the reason is caught.
func TestHandleSecretGet_SurfacesLockReasonNote(t *testing.T) {
	const reason = "2 secret(s) can't be decrypted with the current master key"
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterSecretServiceServer(srv, &lockReasonSecretServer{resp: &generated.ListSecretsResponse{
		Status:  &generated.Status{Code: int32(codes.OK), Message: reason},
		Secrets: []*generated.Secret{{Name: "creds", Namespace: "default"}},
	}})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	// The note goes straight to os.Stderr; capture it.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	old := os.Stderr
	os.Stderr = w

	opts := &getOptions{outputFormat: "json"}
	opts.namespace = "default"
	opts.addressOverride = lis.Addr().String()
	runErr := handleSecretGet(&cobra.Command{}, opts, "")

	_ = w.Close()
	os.Stderr = old
	out, _ := io.ReadAll(r)

	require.NoError(t, runErr)
	require.Contains(t, string(out), reason, "the list path should print the server's lock reason to stderr")
}

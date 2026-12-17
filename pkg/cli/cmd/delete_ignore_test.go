package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --ignore-not-found passes only the server's NotFound. A server failure
// whose text says "not found", as a corrupt Badger read's does, must fail.
func TestDeleteOptions_IgnoresOnlyNotFound(t *testing.T) {
	missing := fmt.Errorf("service %w: default/web", client.ErrNotFound)
	failed := errors.New("failed to delete service: read service default/web for deletion: file with ID: 3 not found (code 13)")

	opts := &deleteOptions{ignoreNotFound: true}
	assert.True(t, opts.ignores(missing))
	assert.False(t, opts.ignores(failed))
	assert.False(t, (&deleteOptions{}).ignores(missing), "without the flag")
}

// serviceLookup answers every service lookup with err.
type serviceLookup struct {
	generated.UnimplementedServiceServiceServer
	err error
}

func (s serviceLookup) GetService(context.Context, *generated.GetServiceRequest) (*generated.ServiceResponse, error) {
	return nil, s.err
}

// Without --force, the service is looked up to show what would be deleted.
func TestRunServiceDelete_IgnoresNotFoundBeforeConfirming(t *testing.T) {
	t.Setenv("RUNE_CLI_CONFIG", filepath.Join(t.TempDir(), "none.yaml"))
	abandon := false
	del := func(lookup error, ignore bool) error {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := grpc.NewServer()
		generated.RegisterServiceServiceServer(srv, serviceLookup{err: lookup})
		go func() { _ = srv.Serve(lis) }()
		defer srv.Stop()
		opts := &deleteOptions{ignoreNotFound: ignore, abandonFinalizers: abandon, output: "text"}
		opts.namespace, opts.addressOverride = "default", lis.Addr().String()
		return runServiceDelete(context.Background(), "ghost", opts)
	}

	missing := status.Error(codes.NotFound, "service not found")
	for _, abandon = range []bool{false, true} {
		require.NoError(t, del(missing, true))
		require.ErrorIs(t, del(missing, false), client.ErrNotFound)
		require.ErrorContains(t, del(status.Error(codes.Internal, "file with ID: 3 not found"), true), "file with ID")
	}
}

func TestAskYesNo(t *testing.T) {
	const unanswered = "nothing was deleted"
	for _, tc := range []struct {
		input           string
		piped, atPrompt string
	}{
		{"y\n", "yes", "yes"}, {"YES\r\n", "yes", "yes"}, {"y", "yes", "yes"},
		{"n\n", "no", "no"}, {"No", "no", "no"},
		{"\n", unanswered, "no"}, {"sure\n", unanswered, unanswered}, {"y n\n", unanswered, unanswered},
		{"rune delete service next\n", unanswered, unanswered},
		{"", unanswered, unanswered}, {"sure", unanswered, unanswered},
	} {
		for terminal, want := range map[bool]string{false: tc.piped, true: tc.atPrompt} {
			got, err := askYesNo(strings.NewReader(tc.input), terminal, "")
			if want == unanswered {
				require.ErrorContains(t, err, want, "input %q, terminal %v", tc.input, terminal)
				continue
			}
			require.NoError(t, err, "input %q, terminal %v", tc.input, terminal)
			assert.Equal(t, want == "yes", got, "input %q, terminal %v", tc.input, terminal)
		}
	}
	// nohup gives a command a stdin that fails to read, not an empty one.
	_, err := askYesNo(iotest.ErrReader(os.ErrInvalid), false, "")
	require.ErrorContains(t, err, unanswered)
}

func TestReadLine_LeavesTheRest(t *testing.T) {
	in := strings.NewReader("y\nyes\r\nrest\nlast")
	for range 2 {
		got, err := askYesNo(in, false, "")
		require.NoError(t, err)
		assert.True(t, got)
	}
	line, err := readLine(in)
	require.NoError(t, err)
	assert.Equal(t, "rest\n", line)
	line, err = readLine(iotest.DataErrReader(in))
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, "last", line)
}

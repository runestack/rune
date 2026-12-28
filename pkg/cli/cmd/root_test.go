package cmd

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Execute calls os.Exit, so exercise the real command boundary in a child process.
func TestExecuteErrorStreams(t *testing.T) {
	const helper = "RUNE_TEST_ERROR_STREAMS"
	if mode := os.Getenv(helper); mode != "" {
		rootCmd.SetArgs([]string{"test-error"})
		rootCmd.AddCommand(&cobra.Command{
			Use: "test-error",
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, err := cmd.OutOrStdout().Write([]byte("payload\n"))
				if err != nil {
					return err
				}
				switch mode {
				case "grpc":
					return status.Error(codes.NotFound, "not found")
				case "remote":
					return &client.ExitError{Code: 17}
				default:
					return errors.New("command failed")
				}
			},
		})
		Execute()
		return
	}

	for _, tc := range []struct {
		mode   string
		code   int
		stderr string
	}{
		{"plain", 1, "command failed\n"},
		{"grpc", 1, "Error: not found\n"},
		{"remote", 17, ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestExecuteErrorStreams$")
			cmd.Env = append(os.Environ(), helper+"="+tc.mode, "HOME="+t.TempDir(), "RUNE_CLI_CONFIG=")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			var exit *exec.ExitError
			require.ErrorAs(t, cmd.Run(), &exit)
			require.Equal(t, tc.code, exit.ExitCode())
			require.Equal(t, "payload\n", stdout.String())
			require.Equal(t, tc.stderr, stderr.String())
		})
	}
}

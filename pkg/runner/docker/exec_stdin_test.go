package docker

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/stretchr/testify/require"
)

// A command that reads its input to the end answers only once stdin is
// closed, and its output and exit code still arrive after that.
func TestDockerExecStream_CloseStdinEndsInput(t *testing.T) {
	cli := skipIfDockerUnavailable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	created, err := cli.ContainerCreate(ctx, &container.Config{
		Image:  "alpine:latest",
		Cmd:    []string{"sleep", "60"},
		Labels: map[string]string{"rune.test": "exec-stdin"},
	}, nil, nil, nil, fmt.Sprintf("rune-exec-stdin-%d", time.Now().UnixNano()))
	if err != nil {
		t.Skip("alpine:latest is not available:", err)
	}
	t.Cleanup(func() {
		_ = cli.ContainerRemove(context.Background(), created.ID, container.RemoveOptions{Force: true})
	})
	require.NoError(t, cli.ContainerStart(ctx, created.ID, container.StartOptions{}))

	cases := []struct {
		name  string
		tty   bool
		input string
		want  []string // the last words of the output
	}{
		{"no tty", false, "hello\n", []string{"6", "done"}},
		{"tty", true, "hello\n", []string{"6", "done"}},
		// One Ctrl-D only passes on an unfinished line.
		{"tty, unfinished line", true, "abc", []string{"abc3", "done"}}, // the echo and wc share a line
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream, err := NewDockerExecStream(ctx, cli, created.ID, "test", runner.ExecOptions{
				Command: []string{"sh", "-c", "wc -c; echo done; exit 3"},
				TTY:     tc.tty,
			}, log.NewLogger())
			require.NoError(t, err)
			defer stream.Close()

			_, err = stream.Write([]byte(tc.input))
			require.NoError(t, err)
			require.NoError(t, stream.CloseStdin())

			out := make(chan string, 1)
			go func() {
				b, _ := io.ReadAll(stream)
				out <- string(b)
			}()
			select {
			case got := <-out:
				// A terminal echoes the input, and ends lines with \r\n.
				words := strings.Fields(got)
				require.GreaterOrEqual(t, len(words), len(tc.want), "output %q", got)
				require.Equal(t, tc.want, words[len(words)-len(tc.want):], "output %q", got)
			case <-time.After(20 * time.Second):
				t.Fatal("the command never saw the end of its input")
			}
			code, err := stream.ExitCode()
			require.NoError(t, err)
			require.Equal(t, 3, code)
		})
	}
}

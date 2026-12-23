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

	for _, tty := range []bool{false, true} {
		t.Run(fmt.Sprintf("tty=%v", tty), func(t *testing.T) {
			stream, err := NewDockerExecStream(ctx, cli, created.ID, "test", runner.ExecOptions{
				Command: []string{"sh", "-c", "wc -c; echo done; exit 3"},
				TTY:     tty,
			}, log.NewLogger())
			require.NoError(t, err)
			defer stream.Close()

			_, err = stream.Write([]byte("hello\n"))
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
				lines := strings.Fields(got)
				require.GreaterOrEqual(t, len(lines), 2, "output %q", got)
				require.Equal(t, []string{"6", "done"}, lines[len(lines)-2:], "output %q", got)
			case <-time.After(20 * time.Second):
				t.Fatal("the command never saw the end of its input")
			}
			code, err := stream.ExitCode()
			require.NoError(t, err)
			require.Equal(t, 3, code)
		})
	}
}

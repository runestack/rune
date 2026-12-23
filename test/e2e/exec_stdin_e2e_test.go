//go:build e2e
// +build e2e

package e2e

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/test/e2e/harness"
)

// The end of the client's input reaches a command in a container, and its
// output and exit code still come back. A client that never ends its
// input works as before.
func TestExec_EndOfInputReachesContainer(t *testing.T) {
	harness.RequireDocker(t)
	ctx := harness.New(t)

	svcFile := filepath.Join(t.TempDir(), "exec-stdin.yaml")
	if err := os.WriteFile(svcFile, []byte(`
service:
  name: exec-stdin
  image: "alpine:latest"
  imagePull: missing
  scale: 1
  command: sh
  args: ["-c", "trap 'exit 0' TERM; while :; do sleep 1; done"]
`), 0o644); err != nil {
		t.Fatalf("write service file: %v", err)
	}
	ctx.CLI.MustRun(t, "cast", svcFile, "--detach", "--release", "exec-stdin")
	inst := generated.NewInstanceServiceClient(ctx.Conn())
	ctx.Eventually(3*time.Minute, "exec-stdin to reach Running", func() bool {
		return runningInstanceCount(t, ctx, inst, "exec-stdin") == 1
	})

	t.Run("client ends its input", func(t *testing.T) {
		out, code := execWithInput(t, ctx, []string{"sh", "-c", "wc -c; exit 3"}, "hello\n", true)
		if strings.TrimSpace(out) != "6" || code != 3 {
			t.Fatalf("got output %q and exit code %d, want 6 and 3", out, code)
		}
	})
	t.Run("client never ends its input", func(t *testing.T) {
		out, code := execWithInput(t, ctx, []string{"sh", "-c", "head -c 2; exit 4"}, "hi", false)
		if out != "hi" || code != 4 {
			t.Fatalf("got output %q and exit code %d, want hi and 4", out, code)
		}
	})
}

func execWithInput(t *testing.T, ctx *harness.Context, command []string, input string, endInput bool) (string, int32) {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := generated.NewExecServiceClient(ctx.Conn()).StreamExec(c)
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}
	if err := stream.Send(&generated.ExecRequest{Request: &generated.ExecRequest_Init{Init: &generated.ExecInitRequest{
		Target:  &generated.ExecInitRequest_ServiceName{ServiceName: "exec-stdin"},
		Command: command,
	}}}); err != nil {
		t.Fatalf("send init: %v", err)
	}
	if err := stream.Send(&generated.ExecRequest{Request: &generated.ExecRequest_Stdin{Stdin: []byte(input)}}); err != nil {
		t.Fatalf("send stdin: %v", err)
	}
	if endInput {
		if err := stream.CloseSend(); err != nil {
			t.Fatalf("close send: %v", err)
		}
	}
	var out bytes.Buffer
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			t.Fatalf("session ended without an exit code; output %q", out.String())
		}
		if err != nil {
			t.Fatalf("recv: %v (output so far %q)", err, out.String())
		}
		switch r := resp.Response.(type) {
		case *generated.ExecResponse_Stdout:
			out.Write(r.Stdout)
		case *generated.ExecResponse_Status:
			if r.Status.Code != 0 {
				t.Fatalf("exec failed: %s", r.Status.Message)
			}
		case *generated.ExecResponse_Exit:
			return out.String(), r.Exit.Code
		}
	}
}

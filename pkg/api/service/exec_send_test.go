package service

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
)

// frameRecorder fakes the server's end of StreamExec. It notes whether two
// sends ever overlapped, which gRPC doesn't allow on one stream, and any
// send after the session has returned.
type frameRecorder struct {
	grpc.ServerStream
	ctx context.Context

	inFlight   atomic.Int32
	overlapped atomic.Bool
	returned   atomic.Bool
	sentLate   atomic.Bool

	mu        sync.Mutex
	stderr    bytes.Buffer
	exitAfter string // stderr received before the exit code
	exited    bool
}

func (f *frameRecorder) Context() context.Context { return f.ctx }

// Recv is a client that never ends its input.
func (f *frameRecorder) Recv() (*generated.ExecRequest, error) {
	<-f.ctx.Done()
	return nil, f.ctx.Err()
}

func (f *frameRecorder) Send(resp *generated.ExecResponse) error {
	if f.returned.Load() {
		f.sentLate.Store(true)
	}
	if f.inFlight.Add(1) > 1 {
		f.overlapped.Store(true)
	}
	defer f.inFlight.Add(-1)
	time.Sleep(time.Millisecond) // a client on a slow link
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r := resp.Response.(type) {
	case *generated.ExecResponse_Stderr:
		f.stderr.Write(r.Stderr)
	case *generated.ExecResponse_Exit:
		f.exited = true
		f.exitAfter = f.stderr.String()
	}
	return nil
}

// chunks returns n chunks of text, then EOF, waiting before each.
type chunks struct {
	text  string
	n     int
	pause time.Duration
}

func (c *chunks) Read(p []byte) (int, error) {
	if c.n == 0 {
		return 0, io.EOF
	}
	time.Sleep(c.pause)
	c.n--
	return copy(p, c.text), nil
}

// twoStreamProcess writes to stdout and stderr at once.
type twoStreamProcess struct {
	stdout, stderr io.Reader
}

func (p *twoStreamProcess) Read(b []byte) (int, error)       { return p.stdout.Read(b) }
func (p *twoStreamProcess) Stderr() io.Reader                { return p.stderr }
func (p *twoStreamProcess) Write(b []byte) (int, error)      { return len(b), nil }
func (p *twoStreamProcess) CloseStdin() error                { return nil }
func (p *twoStreamProcess) ResizeTerminal(_, _ uint32) error { return nil }
func (p *twoStreamProcess) Signal(string) error              { return nil }
func (p *twoStreamProcess) Close() error                     { return nil }
func (p *twoStreamProcess) ExitCode() (int, error)           { return 0, nil }

func runRecorded(t *testing.T, p *twoStreamProcess) *frameRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &frameRecorder{ctx: ctx}
	svc := NewExecService(log.NewLogger(), orchestrator.NewFakeOrchestrator())
	done := make(chan error, 1)
	go func() { done <- svc.runExecSession(f, p) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	return f
}

// stdout, stderr and the exit code go out one at a time.
func TestExecSession_SendsOneFrameAtATime(t *testing.T) {
	f := runRecorded(t, &twoStreamProcess{
		stdout: &chunks{text: "out", n: 200},
		stderr: &chunks{text: "err", n: 200},
	})
	require.False(t, f.overlapped.Load(), "two sends overlapped")
}

// stderr that is still coming when stdout ends arrives in full, before the
// exit code.
func TestExecSession_StderrArrivesBeforeExit(t *testing.T) {
	f := runRecorded(t, &twoStreamProcess{
		stdout: &chunks{text: "out", n: 1},
		stderr: &chunks{text: "err\n", n: 10, pause: 100 * time.Millisecond},
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	require.True(t, f.exited)
	require.Equal(t, strings.Repeat("err\n", 10), f.exitAfter)
}

// blockedReader never returns, as stderr of a command that still runs.
type blockedReader struct{ ctx context.Context }

func (b blockedReader) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, io.EOF
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// A session that fails doesn't wait for stderr before it ends.
func TestExecSession_FailureDoesNotWaitForStderr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &frameRecorder{ctx: ctx}
	svc := NewExecService(log.NewLogger(), orchestrator.NewFakeOrchestrator())
	done := make(chan error, 1)
	go func() {
		done <- svc.runExecSession(f, &twoStreamProcess{stdout: failingReader{}, stderr: blockedReader{ctx}})
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the failed session waited for stderr")
	}
}

// Output a handler has already read is not sent once the session has
// returned, here after stdout failed while stderr kept coming.
func TestExecSession_NoSendAfterReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &frameRecorder{ctx: ctx}
	svc := NewExecService(log.NewLogger(), orchestrator.NewFakeOrchestrator())
	err := svc.runExecSession(f, &twoStreamProcess{
		stdout: failingReader{},
		stderr: &chunks{text: "err", n: 2000},
	})
	f.returned.Store(true)
	require.Error(t, err)
	time.Sleep(200 * time.Millisecond)
	require.False(t, f.sentLate.Load(), "a frame was sent after the session returned")
}

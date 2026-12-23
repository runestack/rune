package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
)

// clientStream plays the client side of StreamExec. A closed requests
// channel is the client closing its sending side; an open one that runs
// dry is an older client, which never does.
type clientStream struct {
	grpc.ServerStream
	ctx      context.Context
	requests chan *generated.ExecRequest

	mu     sync.Mutex
	stdout bytes.Buffer
	exit   *generated.ExitInfo
	status *generated.Status
}

func (c *clientStream) Context() context.Context { return c.ctx }

func (c *clientStream) Recv() (*generated.ExecRequest, error) {
	select {
	case req, ok := <-c.requests:
		if !ok {
			return nil, io.EOF
		}
		return req, nil
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	}
}

func (c *clientStream) Send(resp *generated.ExecResponse) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch r := resp.Response.(type) {
	case *generated.ExecResponse_Stdout:
		c.stdout.Write(r.Stdout)
	case *generated.ExecResponse_Exit:
		c.exit = r.Exit
	case *generated.ExecResponse_Status:
		c.status = r.Status
	}
	return nil
}

// countingProcess stands in for `sh -c 'wc -c; exit 3'`: it prints how
// many bytes it read once its input ends. With endsAlone it instead
// answers after the first write, as a command that doesn't wait for the
// end of its input would.
type countingProcess struct {
	endsAlone bool

	mu         sync.Mutex
	input      int
	stdinEnded bool
	finished   chan struct{}
	once       sync.Once
	readDone   bool
}

func newCountingProcess(endsAlone bool) *countingProcess {
	return &countingProcess{endsAlone: endsAlone, finished: make(chan struct{})}
}

func (p *countingProcess) finish() { p.once.Do(func() { close(p.finished) }) }

func (p *countingProcess) Write(b []byte) (int, error) {
	p.mu.Lock()
	p.input += len(b)
	p.mu.Unlock()
	if p.endsAlone {
		p.finish()
	}
	return len(b), nil
}

func (p *countingProcess) CloseStdin() error {
	p.mu.Lock()
	p.stdinEnded = true
	p.mu.Unlock()
	p.finish()
	return nil
}

func (p *countingProcess) Read(b []byte) (int, error) {
	<-p.finished
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.readDone {
		return 0, io.EOF
	}
	p.readDone = true
	return copy(b, fmt.Sprintf("%d\n", p.input)), nil
}

func (p *countingProcess) Stderr() io.Reader                { return bytes.NewReader(nil) }
func (p *countingProcess) ResizeTerminal(_, _ uint32) error { return nil }
func (p *countingProcess) Signal(string) error              { return nil }
func (p *countingProcess) Close() error                     { p.finish(); return nil }

func (p *countingProcess) ExitCode() (int, error) {
	<-p.finished
	return 3, nil
}

func (p *countingProcess) inputEnded() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stdinEnded
}

func (c *clientStream) result() (stdout string, exit *generated.ExitInfo, status *generated.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdout.String(), c.exit, c.status
}

func stdinFrame(s string) *generated.ExecRequest {
	return &generated.ExecRequest{Request: &generated.ExecRequest_Stdin{Stdin: []byte(s)}}
}

func runSession(t *testing.T, c *clientStream, p *countingProcess) {
	t.Helper()
	svc := NewExecService(log.NewLogger(), orchestrator.NewFakeOrchestrator())
	done := make(chan error, 1)
	go func() { done <- svc.runExecSession(c, p) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
}

// When the client has sent all its input, the process sees the end of it,
// and its output and exit code still reach the client.
func TestExecSession_ClientEndOfInputReachesProcess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &clientStream{ctx: ctx, requests: make(chan *generated.ExecRequest, 2)}
	c.requests <- stdinFrame("hello\n")
	close(c.requests)
	p := newCountingProcess(false)

	runSession(t, c, p)

	stdout, exit, status := c.result()
	require.True(t, p.inputEnded())
	require.Equal(t, "6\n", stdout)
	require.Nil(t, status, "the exit code must be known")
	require.NotNil(t, exit)
	require.EqualValues(t, 3, exit.Code)
}

// An older client never closes its sending side. The session ends with
// the process, as before.
func TestExecSession_ClientThatNeverEndsInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &clientStream{ctx: ctx, requests: make(chan *generated.ExecRequest, 1)}
	c.requests <- stdinFrame("hi")
	p := newCountingProcess(true)

	runSession(t, c, p)

	stdout, exit, _ := c.result()
	require.False(t, p.inputEnded())
	require.Equal(t, "2\n", stdout)
	require.NotNil(t, exit)
	require.EqualValues(t, 3, exit.Code)
}

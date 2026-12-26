package client

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/runestack/rune/pkg/api/generated"
)

// fakeExecStream is a minimal ExecService_StreamExecClient for client tests.
type fakeExecStream struct {
	mu        sync.Mutex
	stdin     strings.Builder
	closed    chan struct{}
	closeOnce sync.Once
	exit      *generated.ExitInfo
}

func newFakeExecStream() *fakeExecStream {
	return &fakeExecStream{
		closed: make(chan struct{}),
		exit:   &generated.ExitInfo{Code: 0},
	}
}

func (f *fakeExecStream) Send(req *generated.ExecRequest) error {
	if data := req.GetStdin(); data != nil {
		f.mu.Lock()
		f.stdin.Write(data)
		f.mu.Unlock()
	}
	return nil
}

func (f *fakeExecStream) Recv() (*generated.ExecResponse, error) {
	// Wait for the client to finish its stdin input (or time out on base code
	// that never sends any), then report the command exit.
	select {
	case <-f.closed:
	case <-time.After(500 * time.Millisecond):
	}
	return &generated.ExecResponse{Response: &generated.ExecResponse_Exit{Exit: f.exit}}, nil
}

func (f *fakeExecStream) Header() (metadata.MD, error) { return nil, nil }
func (f *fakeExecStream) Trailer() metadata.MD         { return nil }
func (f *fakeExecStream) CloseSend() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}
func (f *fakeExecStream) Context() context.Context { return context.Background() }
func (f *fakeExecStream) SendMsg(m any) error      { return nil }
func (f *fakeExecStream) RecvMsg(m any) error      { return io.EOF }

func (f *fakeExecStream) stdinText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stdin.String()
}

func (f *fakeExecStream) wasClosed() bool {
	select {
	case <-f.closed:
		return true
	default:
		return false
	}
}

func TestRunNonInteractiveForwardsStdin(t *testing.T) {
	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdin = r
	defer func() {
		os.Stdin = oldStdin
		_ = r.Close()
	}()
	if _, err := io.WriteString(w, "select 42;\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = w.Close()

	stream := newFakeExecStream()
	session := &ExecSession{stream: stream, stdin: true}
	if err := session.RunNonInteractive(); err != nil {
		t.Fatalf("RunNonInteractive: %v", err)
	}
	if got := stream.stdinText(); got != "select 42;\n" {
		t.Fatalf("stdin forwarded = %q, want %q", got, "select 42;\n")
	}
	if !stream.wasClosed() {
		t.Fatal("stdin send side was not closed after EOF")
	}
}

func TestRunNonInteractiveDoesNotReadStdinWithoutFlag(t *testing.T) {
	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdin = r
	defer func() {
		os.Stdin = oldStdin
		_ = r.Close()
	}()
	if _, err := io.WriteString(w, "should not be read\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = w.Close()

	stream := newFakeExecStream()
	session := &ExecSession{stream: stream}
	if err := session.RunNonInteractive(); err != nil {
		t.Fatalf("RunNonInteractive: %v", err)
	}
	if got := stream.stdinText(); got != "" {
		t.Fatalf("stdin forwarded without -i/--stdin: %q", got)
	}
	if stream.wasClosed() {
		t.Fatal("send side was closed without -i/--stdin")
	}
}

func TestSendSignalAfterStdinEOFDoesNotSend(t *testing.T) {
	stream := newFakeExecStream()
	session := &ExecSession{stream: stream, stdin: true}
	session.forwardStdin(strings.NewReader("select 42;\n"))
	if err := session.SendSignal("SIGINT"); !errors.Is(err, ErrSendClosed) {
		t.Fatalf("SendSignal after CloseSend = %v, want ErrSendClosed", err)
	}
}

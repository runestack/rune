package client

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// testExecServer is a real gRPC ExecService that records stdin and signals and
// reports success only once the client closes its send side (stdin EOF).
type testExecServer struct {
	generated.UnimplementedExecServiceServer
	mu      sync.Mutex
	stdin   strings.Builder
	signals []string
	gotSig  chan string
}

func (s *testExecServer) StreamExec(stream grpc.BidiStreamingServer[generated.ExecRequest, generated.ExecResponse]) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			// Client closed the send side: report exit 0 so the session ends.
			return stream.Send(&generated.ExecResponse{
				Response: &generated.ExecResponse_Exit{Exit: &generated.ExitInfo{Code: 0}},
			})
		}
		if err != nil {
			return err
		}
		switch r := req.GetRequest().(type) {
		case *generated.ExecRequest_Stdin:
			s.mu.Lock()
			s.stdin.Write(r.Stdin)
			s.mu.Unlock()
		case *generated.ExecRequest_Signal:
			s.mu.Lock()
			s.signals = append(s.signals, r.Signal.GetName())
			s.mu.Unlock()
			select {
			case s.gotSig <- r.Signal.GetName():
			default:
			}
		}
	}
}

func (s *testExecServer) stdinText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdin.String()
}

func newTestExecStream(t *testing.T) (*ExecSession, *testExecServer) {
	t.Helper()
	lis := bufconn.Listen(1 << 16)
	srv := &testExecServer{gotSig: make(chan string, 4)}
	gs := grpc.NewServer()
	generated.RegisterExecServiceServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(_ context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(context.Background())
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	stream, err := generated.NewExecServiceClient(conn).StreamExec(context.Background())
	if err != nil {
		t.Fatalf("StreamExec: %v", err)
	}
	return &ExecSession{stream: stream, logger: log.GetDefaultLogger(), stdin: true}, srv
}

// TestRunNonInteractiveStdinAgainstGRPCServer runs the stdin path against a
// real gRPC exec server whose command reads until EOF: the server only exits
// after the client closes the send side at stdin EOF.
func TestRunNonInteractiveStdinAgainstGRPCServer(t *testing.T) {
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

	session, srv := newTestExecStream(t)
	done := make(chan error, 1)
	go func() { done <- session.RunNonInteractive() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunNonInteractive: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunNonInteractive did not finish after stdin EOF")
	}
	if got := srv.stdinText(); got != "select 42;\n" {
		t.Fatalf("server received stdin %q, want %q", got, "select 42;\n")
	}
}

func TestSendSignalReachesGRPCServerAndStopsAfterClose(t *testing.T) {
	session, srv := newTestExecStream(t)
	if err := session.SendSignal("SIGINT"); err != nil {
		t.Fatalf("SendSignal before close: %v", err)
	}
	select {
	case got := <-srv.gotSig:
		if got != "SIGINT" {
			t.Fatalf("server got signal %q, want SIGINT", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive SIGINT")
	}
	session.forwardStdin(strings.NewReader("data"))
	if err := session.SendSignal("SIGTERM"); !errors.Is(err, ErrSendClosed) {
		t.Fatalf("SendSignal after close = %v, want ErrSendClosed", err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.signals) != 1 || srv.signals[0] != "SIGINT" {
		t.Fatalf("server signals = %v, want [SIGINT]", srv.signals)
	}
}

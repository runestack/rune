package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/utils"
	"golang.org/x/term"
	"google.golang.org/grpc/codes"
)

// ExecClient provides methods for executing commands in instances.
type ExecClient struct {
	client *Client
	logger log.Logger
	exec   generated.ExecServiceClient
}

// NewExecClient creates a new exec client.
func NewExecClient(client *Client) *ExecClient {
	return &ExecClient{
		client: client,
		logger: client.logger.WithComponent("exec-client"),
		exec:   generated.NewExecServiceClient(client.conn),
	}
}

// ExecOptions defines the configuration for command execution.
type ExecOptions struct {
	Command        []string          // Command and arguments to execute
	Env            map[string]string // Environment variables to set
	WorkingDir     string            // Working directory for the command
	TTY            bool              // Whether to allocate a pseudo-TTY
	TerminalWidth  uint32            // Initial terminal width
	TerminalHeight uint32            // Initial terminal height
	Timeout        time.Duration     // Timeout for the exec session
	// Debug requests a postmortem inspection session against a Failed
	// instance. The server creates an ephemeral sidecar container with
	// the failing instance's image/env/mounts and a sleep entrypoint, so
	// the inner command runs against the same state without re-triggering
	// the original crash. Only valid for instance-ID targets.
	Debug bool
	// Stdin asks the non-interactive session to forward this process's stdin
	// (when it is not a terminal) to the remote command and close the send
	// side at EOF. Off by default so ordinary exec invocations never read it.
	Stdin bool
}

// ExecSession represents an active exec session.
type ExecSession struct {
	stream generated.ExecService_StreamExecClient
	client *ExecClient
	logger log.Logger

	// sendMu serializes stream.Send and CloseSend: concurrent Send calls on a
	// gRPC client stream are not safe, and nothing may be sent after CloseSend.
	sendMu     sync.Mutex
	sendClosed bool
	stdin      bool
}

// ErrSendClosed is returned when a frame is sent after the send side closed.
var ErrSendClosed = errors.New("exec stream send side is closed")

// send writes one request frame unless the send side has already closed.
func (s *ExecSession) send(req *generated.ExecRequest) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.sendClosed {
		return ErrSendClosed
	}
	return s.stream.Send(req)
}

// closeSend marks the send side closed and closes it once.
func (s *ExecSession) closeSend() error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.sendClosed {
		return nil
	}
	s.sendClosed = true
	return s.stream.CloseSend()
}

// NewExecSession creates a new exec session.
func (e *ExecClient) NewExecSession(ctx context.Context) (*ExecSession, error) {
	stream, err := e.exec.StreamExec(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create exec stream: %w", err)
	}

	return &ExecSession{
		stream: stream,
		client: e,
		logger: e.logger.WithComponent("exec-session"),
	}, nil
}

// InitializeInstanceTarget initializes the exec session with the given options.
func (s *ExecSession) InitializeInstanceTarget(target string, namespace string, options *ExecOptions) error {
	s.stdin = options.Stdin
	initReq := &generated.ExecInitRequest{
		Target: &generated.ExecInitRequest_InstanceId{
			InstanceId: target,
		},
		Namespace:  namespace,
		Command:    options.Command,
		Env:        options.Env,
		WorkingDir: options.WorkingDir,
		Tty:        options.TTY,
		Debug:      options.Debug,
	}

	// Set terminal size if TTY is enabled
	if options.TTY && (options.TerminalWidth > 0 || options.TerminalHeight > 0) {
		initReq.TerminalSize = &generated.TerminalSize{
			Width:  options.TerminalWidth,
			Height: options.TerminalHeight,
		}
	}

	// Send initialization request
	req := &generated.ExecRequest{
		Request: &generated.ExecRequest_Init{
			Init: initReq,
		},
	}

	if err := s.send(req); err != nil {
		return fmt.Errorf("failed to send exec init request: %w", err)
	}

	return nil
}

// InitializeServiceTarget initializes the exec session with the given options.
func (s *ExecSession) InitializeServiceTarget(target string, namespace string, options *ExecOptions) error {
	s.stdin = options.Stdin
	initReq := &generated.ExecInitRequest{
		Target: &generated.ExecInitRequest_ServiceName{
			ServiceName: target,
		},
		Namespace:  namespace,
		Command:    options.Command,
		Env:        options.Env,
		WorkingDir: options.WorkingDir,
		Tty:        options.TTY,
	}

	// Set terminal size if TTY is enabled
	if options.TTY && (options.TerminalWidth > 0 || options.TerminalHeight > 0) {
		initReq.TerminalSize = &generated.TerminalSize{
			Width:  options.TerminalWidth,
			Height: options.TerminalHeight,
		}
	}

	// Send initialization request
	req := &generated.ExecRequest{
		Request: &generated.ExecRequest_Init{
			Init: initReq,
		},
	}

	if err := s.send(req); err != nil {
		return fmt.Errorf("failed to send exec init request: %w", err)
	}

	return nil
}

// RunInteractive runs an interactive exec session.
func (s *ExecSession) RunInteractive() error {
	// Get terminal state
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return fmt.Errorf("failed to make terminal raw: %w", err)
	}

	// Ensure terminal is restored when we exit
	defer func() {
		term.Restore(int(os.Stdin.Fd()), oldState)
	}()

	// Set up signal handling
	// IMPORTANT: In TTY mode we should NOT translate Ctrl+C into SIGINT here.
	// Docker's behavior for `exec -it` is to pass raw 0x03 (ETX) bytes through
	// the PTY and let the remote shell decide what to do. So we only watch for
	// terminal resize (SIGWINCH) in interactive mode.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGWINCH)
	defer signal.Stop(sigChan)

	// Start goroutines for I/O handling
	errChan := make(chan error, 2)
	doneChan := make(chan struct{})

	// Handle stdin
	go func() {
		buffer := make([]byte, 1024)
		for {
			select {
			case <-doneChan:
				return
			default:
			}

			n, err := os.Stdin.Read(buffer)
			if err != nil {
				if err == io.EOF {
					return
				}
				errChan <- fmt.Errorf("stdin read error: %w", err)
				return
			}

			if n > 0 {
				// Everything, including "exit" and Ctrl-D, goes to the remote
				// terminal: the shell decides whether to end, and its exit
				// frame ends the session with its real code.
				req := &generated.ExecRequest{
					Request: &generated.ExecRequest_Stdin{
						Stdin: buffer[:n],
					},
				}

				if err := s.send(req); err != nil {
					errChan <- fmt.Errorf("failed to send stdin: %w", err)
					return
				}
			}
		}
	}()

	// Handle stdout/stderr and responses
	go func() {
		for {
			resp, err := s.stream.Recv()
			if err != nil {
				s.logger.Debug("CLIENT: Stream recv error", log.Err(err), log.Bool("isEOF", err == io.EOF))
				// Only EOF ends a session cleanly. A reset or dropped
				// connection mid-session is a failure, not an ending.
				if err == io.EOF {
					s.logger.Debug("CLIENT: Stream ended gracefully")
					close(doneChan) // Signal stdin to stop
					errChan <- nil
					return
				}
				errChan <- fmt.Errorf("stream recv error: %w", err)
				return
			}

			// Check if this is an exit response
			if exitResp := resp.GetExit(); exitResp != nil {
				s.logger.Debug("CLIENT: Received exit response", log.Int("code", int(exitResp.Code)), log.Bool("signaled", exitResp.Signaled))
				// Signal stdin goroutine to stop
				close(doneChan)
				errChan <- exitResult(exitResp)
				return
			}

			// Handle other response types
			switch r := resp.GetResponse().(type) {
			case *generated.ExecResponse_Stdout:
				s.logger.Debug("CLIENT: Received stdout", log.Int("bytes", len(r.Stdout)))
				if err := s.handleResponse(resp); err != nil {
					errChan <- err
					return
				}
			case *generated.ExecResponse_Stderr:
				s.logger.Debug("CLIENT: Received stderr", log.Int("bytes", len(r.Stderr)))
				if err := s.handleResponse(resp); err != nil {
					errChan <- err
					return
				}
			default:
				s.logger.Debug("CLIENT: Received other response type")
				if err := s.handleResponse(resp); err != nil {
					errChan <- err
					return
				}
			}
		}
	}()

	// Handle signals
	go func() {
		for sig := range sigChan {
			switch sig {
			case syscall.SIGWINCH:
				// Handle terminal resize
				if width, height, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
					req := &generated.ExecRequest{
						Request: &generated.ExecRequest_Resize{
							Resize: &generated.TerminalSize{
								Width:  utils.ToUint32NonNegative(width),
								Height: utils.ToUint32NonNegative(height),
							},
						},
					}
					if err := s.send(req); err != nil {
						errChan <- fmt.Errorf("failed to send resize: %w", err)
						return
					}
				}
			}
		}
	}()

	// Wait for completion or error
	err = <-errChan

	// Close stdin stream to signal server that we're done
	if closeErr := s.closeSend(); closeErr != nil {
		s.logger.Debug("CLIENT: Error closing stream", log.Err(closeErr))
	}

	return err
}

// RunNonInteractive runs a non-interactive exec session. When the session was
// started with Stdin (-i/--stdin), this process's stdin is forwarded to the
// remote process and the send side is closed at EOF so reads finish. The flag
// is explicit, so a terminal stdin is forwarded too (for example
// `rune exec -i svc -- cat`); only auto-TTY selection checks for a terminal.
func (s *ExecSession) RunNonInteractive() error {
	if s.stdin {
		go s.forwardStdin(os.Stdin)
	}
	return s.runNonInteractive()
}

// forwardStdin copies r to the remote process as stdin frames and closes the
// send side when the input ends, so commands that read stdin see EOF.
func (s *ExecSession) forwardStdin(r io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			req := &generated.ExecRequest{
				Request: &generated.ExecRequest_Stdin{
					Stdin: buf[:n],
				},
			}
			if sendErr := s.send(req); sendErr != nil {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				s.logger.Debug("stdin read error", log.Err(err))
			}
			if closeErr := s.closeSend(); closeErr != nil && !errors.Is(closeErr, io.EOF) {
				s.logger.Debug("CLIENT: Error closing stdin stream", log.Err(closeErr))
			}
			return
		}
	}
}

// SendSignal asks the server to deliver a signal to the remote process.
func (s *ExecSession) SendSignal(name string) error {
	req := &generated.ExecRequest{
		Request: &generated.ExecRequest_Signal{
			Signal: &generated.Signal{Name: name},
		},
	}
	if err := s.send(req); err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, ErrSendClosed) {
			return ErrSendClosed
		}
		return fmt.Errorf("failed to send signal %s: %w", name, err)
	}
	return nil
}

// runNonInteractive receives responses until the session reports an exit.
func (s *ExecSession) runNonInteractive() error {
	// Handle responses
	for {
		resp, err := s.stream.Recv()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("stream recv error: %w", err)
		}

		// Check if this is an exit response
		if exitResp := resp.GetExit(); exitResp != nil {
			return exitResult(exitResp)
		}

		// Handle other responses
		if err := s.handleResponse(resp); err != nil {
			return err
		}
	}
}

// handleResponse handles a response from the exec stream.
func (s *ExecSession) handleResponse(resp *generated.ExecResponse) error {
	switch r := resp.GetResponse().(type) {
	case *generated.ExecResponse_Stdout:
		os.Stdout.Write(r.Stdout)
	case *generated.ExecResponse_Stderr:
		os.Stderr.Write(r.Stderr)
	case *generated.ExecResponse_Status:
		if r.Status.Code != int32(codes.OK) {
			return fmt.Errorf("exec error: %s", r.Status.Message)
		}
	}
	return nil
}

// Close closes the exec session.
func (s *ExecSession) Close() error {
	if err := s.closeSend(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// ExitError carries a remote command's non-zero exit code, so the CLI
// can exit with it.
type ExitError struct {
	Code   int
	Signal string
}

func (e *ExitError) Error() string {
	if e.Signal != "" {
		return fmt.Sprintf("command terminated by signal %s (exit code %d)", e.Signal, e.Code)
	}
	return fmt.Sprintf("command exited with code %d", e.Code)
}

// ExitCode is the code the CLI process should exit with.
func (e *ExitError) ExitCode() int { return e.Code }

// exitResult turns the server's exit report into the session's result:
// nil for 0, an *ExitError otherwise.
func exitResult(exit *generated.ExitInfo) error {
	if exit.Code == 0 && !exit.Signaled {
		return nil
	}
	code := int(exit.Code)
	if code == 0 {
		code = 1
	}
	return &ExitError{Code: code, Signal: exit.Signal}
}

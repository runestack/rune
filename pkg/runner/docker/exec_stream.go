package docker

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
)

// DockerClient defines the Docker API methods we need
type DockerClient interface {
	ContainerExecCreate(ctx context.Context, containerID string, config container.ExecOptions) (container.ExecCreateResponse, error)
	ContainerExecAttach(ctx context.Context, execID string, config container.ExecStartOptions) (types.HijackedResponse, error)
	ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error)
	ContainerExecResize(ctx context.Context, execID string, options container.ResizeOptions) error
}

// DockerExecStream implements the runner.ExecStream interface for Docker containers.
type DockerExecStream struct {
	cli           DockerClient
	execID        string
	containerID   string
	instanceID    string
	logger        log.Logger
	hijackedResp  types.HijackedResponse
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	stdout        *readWritePipe
	stderr        *readWritePipe
	combined      io.Reader
	mutex         sync.Mutex
	tty           bool
	closed        atomic.Bool
	exitCodeMutex sync.Mutex
	exitCode      int
	exitKnown     bool // exitCode came from a finished exec
	// midLine records that the last byte written didn't end a line. A
	// terminal then needs two Ctrl-Ds for end-of-input.
	midLine atomic.Bool
}

// errStreamClosed wraps io.ErrClosedPipe so callers can recognise a
// local close with errors.Is.
var errStreamClosed = fmt.Errorf("exec stream is closed: %w", io.ErrClosedPipe)

// NewDockerExecStream creates a new DockerExecStream.
func NewDockerExecStream(
	ctx context.Context,
	cli DockerClient,
	containerID string,
	instanceID string,
	options runner.ExecOptions,
	logger log.Logger,
) (*DockerExecStream, error) {
	// Create cancellable context
	execCtx, cancel := context.WithCancel(ctx)

	// Prepare exec config - using the container package types
	config := container.ExecOptions{
		Cmd:          options.Command,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          options.TTY,
		Detach:       false,
	}

	// Add environment variables if provided
	if len(options.Env) > 0 {
		for k, v := range options.Env {
			config.Env = append(config.Env, fmt.Sprintf("%s=%s", k, v))
		}
	}

	// Add working directory if provided
	if options.WorkingDir != "" {
		config.WorkingDir = options.WorkingDir
	}

	// Create exec instance
	logger.Debug("Creating exec instance",
		log.Str("containerId", containerID),
		log.Str("cmd", fmt.Sprintf("%v", options.Command)))
	resp, err := cli.ContainerExecCreate(execCtx, containerID, config)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create exec: %w", err)
	}

	// Connect to exec instance
	logger.Debug("Connecting to exec instance", log.Str("execId", resp.ID))
	attachResp, err := cli.ContainerExecAttach(execCtx, resp.ID, container.ExecStartOptions{
		Tty: options.TTY,
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to attach to exec: %w", err)
	}

	var stdout, stderr *readWritePipe
	var combined io.Reader

	// Set up I/O streams
	if options.TTY {
		// With TTY, stdout and stderr are combined
		stdout = newReadWritePipe()
		stderr = newReadWritePipe() // Will be mostly unused with TTY
		combined = attachResp.Reader
	} else {
		// Without TTY, use stdcopy to demultiplex
		stdout = newReadWritePipe()
		stderr = newReadWritePipe()

		// We don't need to set combined as we'll handle demuxing explicitly
	}

	// Create the exec stream
	stream := &DockerExecStream{
		cli:          cli,
		execID:       resp.ID,
		containerID:  containerID,
		instanceID:   instanceID,
		logger:       logger.WithComponent("docker-exec-stream"),
		hijackedResp: attachResp,
		ctx:          execCtx,
		cancel:       cancel,
		stdout:       stdout,
		stderr:       stderr,
		combined:     combined,
		tty:          options.TTY,
	}

	// Start handling I/O
	stream.startIOCopy()

	// Set up terminal size if using TTY
	if options.TTY && options.TerminalWidth > 0 && options.TerminalHeight > 0 {
		if err := stream.ResizeTerminal(options.TerminalWidth, options.TerminalHeight); err != nil {
			logger.Warn("Failed to set initial terminal size", log.Err(err))
		}
	}

	return stream, nil
}

// Write sends data to the standard input of the process. It does not
// hold the mutex while writing: a process that is not reading stdin
// blocks the write, and Close, which unblocks it by closing the
// connection, must still be able to run.
func (s *DockerExecStream) Write(p []byte) (n int, err error) {
	if s.closed.Load() {
		return 0, errStreamClosed
	}
	if len(p) > 0 {
		last := p[len(p)-1]
		s.midLine.Store(last != '\n' && last != '\r' && last != 4)
	}
	return s.hijackedResp.Conn.Write(p)
}

// CloseStdin closes only the sending half of the connection, so the
// process sees the end of its input while its output keeps coming. With a
// terminal Docker would close the output instead, so it gets Ctrl-D, which
// the terminal turns into end-of-input. A program in raw mode, such as a
// shell with line editing, reads that as a plain byte and keeps running.
func (s *DockerExecStream) CloseStdin() error {
	if s.closed.Load() {
		return errStreamClosed
	}
	if s.tty {
		eof := []byte{4}
		if s.midLine.Load() {
			// The first only passes on the unfinished line.
			eof = []byte{4, 4}
		}
		_, err := s.hijackedResp.Conn.Write(eof)
		return err
	}
	return s.hijackedResp.CloseWrite()
}

// Read reads data from the standard output of the process.
func (s *DockerExecStream) Read(p []byte) (n int, err error) {
	if s.closed.Load() {
		return 0, errStreamClosed
	}

	return s.stdout.Read(p)
}

// Stderr provides access to the standard error stream of the process.
func (s *DockerExecStream) Stderr() io.Reader {
	return s.stderr
}

// ResizeTerminal resizes the terminal (if TTY was enabled).
func (s *DockerExecStream) ResizeTerminal(width, height uint32) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Load() {
		return errStreamClosed
	}

	if !s.tty {
		return fmt.Errorf("terminal resize requires TTY mode")
	}

	// Using the container package types
	return s.cli.ContainerExecResize(s.ctx, s.execID, container.ResizeOptions{
		Height: uint(height),
		Width:  uint(width),
	})
}

// Signal sends a signal to the process.
func (s *DockerExecStream) Signal(sigName string) error {
	if s.closed.Load() {
		return errStreamClosed
	}

	// Docker doesn't have a direct way to send signals to exec processes
	// For SIGINT, we can send Ctrl+C if TTY is enabled. Written like
	// Write, without the mutex, for the same reason.
	if s.tty && strings.ToUpper(sigName) == "SIGINT" {
		_, err := s.hijackedResp.Conn.Write([]byte{3}) // Ctrl+C
		return err
	}

	// For other signals, we need to create a signal proxy in the container
	// This is a limitation of the Docker API
	s.logger.Warn("Signal not supported for Docker exec", log.Str("signal", sigName))
	return fmt.Errorf("sending signal %s not supported for Docker exec", sigName)
}

// execInspectPollInterval is how often ExitCode polls the Docker API
// while waiting for an exec process to finish. The Docker API has no
// blocking wait for exec instances, so polling is the only option.
const execInspectPollInterval = 50 * time.Millisecond

// execInspectAfterClose bounds the exit-code lookup once the stream's own
// context is gone.
const execInspectAfterClose = 2 * time.Second

// ExitCode blocks until the exec process completes, then returns its
// exit code. The wait is bounded by the stream's context (s.ctx) — a
// probe timeout or Close() unblocks it — so a hung command surfaces as
// an error rather than blocking forever.
func (s *DockerExecStream) ExitCode() (int, error) {
	s.exitCodeMutex.Lock()
	defer s.exitCodeMutex.Unlock()

	// Only a finished exec's code is cached. Errors are not: a transient
	// inspect failure must not answer every later call.
	if s.exitKnown {
		return s.exitCode, nil
	}

	// After Close s.ctx is cancelled, but the exec may well have
	// finished: ask once more on a short budget rather than reporting 0.
	ctx := s.ctx
	if s.closed.Load() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(s.ctx), execInspectAfterClose)
		defer cancel()
	}

	for {
		resp, err := s.cli.ContainerExecInspect(ctx, s.execID)
		if err != nil {
			return 0, fmt.Errorf("failed to inspect exec: %w", err)
		}

		if !resp.Running {
			s.exitCode, s.exitKnown = resp.ExitCode, true
			return s.exitCode, nil
		}

		// Process still running — wait briefly and retry, unless the
		// context (probe timeout / Close) has fired.
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("exec did not complete: %w", ctx.Err())
		case <-time.After(execInspectPollInterval):
		}
	}
}

// Close terminates the exec session and releases resources.
func (s *DockerExecStream) Close() error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	// Cancel context to stop all operations
	s.cancel()

	// Close hijacked connection
	s.hijackedResp.Close()

	// Close the pipes BEFORE waiting on the I/O goroutine. startIOCopy's
	// stdcopy.StdCopy writes command output into these pipes; a health-probe
	// caller only ever calls ExitCode(), never Read(), so an unread pipe makes
	// that write (and thus StdCopy) block forever. Closing the pipes here makes
	// the parked write return ErrClosedPipe so the goroutine can exit — without
	// this, wg.Wait() below deadlocks against it and the probe's Execute never
	// returns (the redis-cli-ping "stuck Starting" bug: readiness never promotes
	// and liveness never fails, so the instance strands in Starting forever).
	s.stdout.Close()
	s.stderr.Close()

	// Wait for I/O goroutines to finish
	s.wg.Wait()

	return nil
}

// startIOCopy starts goroutines to handle I/O copying.
func (s *DockerExecStream) startIOCopy() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.hijackedResp.Close()
		}()

		if s.tty {
			// With TTY, stdout and stderr are combined
			_, err := io.Copy(s.stdout, s.combined)
			if err != nil && !isClosedError(err) {
				s.logger.Warn("Error copying output with TTY", log.Err(err))
			}
		} else {
			// Without TTY, demultiplex stdout and stderr
			_, err := stdcopy.StdCopy(s.stdout, s.stderr, s.hijackedResp.Reader)
			if err != nil && !isClosedError(err) {
				s.logger.Warn("Error copying demultiplexed output", log.Err(err))
			}
		}

		// Close the pipes to signal EOF to readers
		s.stdout.Close()
		s.stderr.Close()

		// After I/O is done, get exit code
		s.exitCodeMutex.Lock()
		defer s.exitCodeMutex.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), execInspectAfterClose)
		defer cancel()
		resp, err := s.cli.ContainerExecInspect(ctx, s.execID)
		if err != nil {
			// Not fatal: ExitCode asks again.
			s.logger.Debug("Inspect after exec output ended failed", log.Err(err))
			return
		}
		if !resp.Running {
			s.exitCode, s.exitKnown = resp.ExitCode, true
		}
	}()
}

// readWritePipe is a pipe that can be read from and written to.
type readWritePipe struct {
	reader *io.PipeReader
	writer *io.PipeWriter
}

// newReadWritePipe creates a new readWritePipe.
func newReadWritePipe() *readWritePipe {
	r, w := io.Pipe()
	return &readWritePipe{
		reader: r,
		writer: w,
	}
}

// Read reads from the pipe.
func (p *readWritePipe) Read(data []byte) (int, error) {
	return p.reader.Read(data)
}

// Write writes to the pipe.
func (p *readWritePipe) Write(data []byte) (int, error) {
	return p.writer.Write(data)
}

// Close closes both ends of the pipe.
func (p *readWritePipe) Close() error {
	err1 := p.reader.Close()
	err2 := p.writer.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// isClosedError checks if an error is due to a closed connection.
func isClosedError(err error) bool {
	if err == nil {
		return false
	}
	return err == io.EOF ||
		strings.Contains(err.Error(), "closed") ||
		strings.Contains(err.Error(), "EOF") ||
		err == io.ErrClosedPipe ||
		err == os.ErrClosed
}

// SliceStringer creates a string formatter for string slices.
type SliceStringer []string

// String implements the fmt.Stringer interface.
func (s SliceStringer) String() string {
	return fmt.Sprintf("%v", []string(s))
}

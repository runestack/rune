package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
)

// ProcessExecStream implements the runner.ExecStream interface for processes.
//
// Callers must Close the stream when done. Its pipes are owned by the
// stream rather than by exec.Cmd, so — unlike a cmd.StdoutPipe stream —
// the stdout and stderr read ends are not released implicitly when the
// process exits. The stdin write end is: the wait goroutine closes it on
// exit, releasing a writer parked on a full pipe.
type ProcessExecStream struct {
	ctx           context.Context
	cancel        context.CancelFunc
	cmd           *exec.Cmd
	instanceID    string
	logger        log.Logger
	stdin         *os.File
	stdout        *os.File
	stderr        *os.File
	mutex         sync.Mutex
	closed        atomic.Bool
	exitCodeMutex sync.Mutex
	exitCode      int
	exitErr       error
	wg            sync.WaitGroup
	doneCh        chan struct{}
	endedAt       atomic.Int64 // UnixNano when the command ended, 0 before
	pastLimit     atomic.Int64 // bytes read after outputAfterExitLimit
	cutOff        atomic.Bool  // output was dropped at outputPastLimitMax
	cutOffTold    atomic.Bool
	stdoutEnded   chan struct{}
	stdoutOnce    sync.Once
	// tty records that the client asked for a terminal. The process
	// runner has no PTY, so Ctrl-D must be turned into end-of-input here.
	tty bool
}

// A child left running in the background can hold the output pipes open
// after the command has ended. The output then ends once none has come for
// outputIdleAfterExit, or outputAfterExitLimit after the command. What is
// in the pipe by then is still read, up to outputPastLimitMax, so a child
// that keeps writing can't hold the session open; output dropped there is
// reported on stderr.
var (
	outputIdleAfterExit  = 2 * time.Second
	outputAfterExitLimit = 30 * time.Second
	outputPastLimitMax   = int64(1 << 20)
)

// pastLimitPoll is how long a read after the limit waits for data. What is
// already in the pipe comes at once.
const pastLimitPoll = 10 * time.Millisecond

const cutOffNote = "rune: output cut off: something the command left running is still writing\n"

// NewProcessExecStream creates a new ProcessExecStream.
func NewProcessExecStream(
	ctx context.Context,
	instanceID string,
	options runner.ExecOptions,
	logger log.Logger,
) (*ProcessExecStream, error) {
	// Create cancellable context
	execCtx, cancel := context.WithCancel(ctx)

	// Create command
	cmd := exec.CommandContext(execCtx, options.Command[0], options.Command[1:]...)

	// Set up environment variables
	if len(options.Env) > 0 {
		env := os.Environ() // Start with current environment
		for k, v := range options.Env {
			env = append(env, fmt.Sprintf("%s=%s", k, v))
		}
		cmd.Env = env
	}

	// Set working directory if provided
	if options.WorkingDir != "" {
		cmd.Dir = options.WorkingDir
	}

	// Set up I/O streams.
	//
	// We deliberately do NOT use cmd.StdinPipe/StdoutPipe/StderrPipe.
	// Those pipes belong to exec.Cmd, and cmd.Wait closes them as soon
	// as the process exits. We call cmd.Wait from a background
	// goroutine (to track the exit code), so with cmd-owned pipes a
	// short-lived command could have its output closed out from under
	// the caller before they ever got to Read it — the reader would
	// see "file already closed" instead of the output. Pipes we make
	// ourselves are not owned by exec.Cmd: the data stays buffered and
	// readable until the caller drains it or calls Close.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create stdin pipe: %w", err)
	}

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		cancel()
		closeFiles(stdinR, stdinW)
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		cancel()
		closeFiles(stdinR, stdinW, stdoutR, stdoutW)
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	// Create the exec stream
	stream := &ProcessExecStream{
		ctx:         execCtx,
		cancel:      cancel,
		cmd:         cmd,
		instanceID:  instanceID,
		logger:      logger.WithComponent("process-exec-stream"),
		stdin:       stdinW,
		stdout:      stdoutR,
		stderr:      stderrR,
		doneCh:      make(chan struct{}),
		stdoutEnded: make(chan struct{}),
		tty:         options.TTY,
	}

	// Start the command
	logger.Debug("Starting command",
		log.Str("instanceId", instanceID),
		log.Str("cmd", fmt.Sprintf("%v", options.Command)))

	startErr := cmd.Start()

	// The child has inherited its ends of the pipes, so drop the
	// parent's copies: that leaves the child (and anything that
	// inherits these descriptors from it) as the only writers. Keeping
	// them open here would make the parent a writer too, and stdout and
	// stderr would never reach EOF at all — EOF arrives once the last
	// writer closes, so a backgrounded grandchild still holds it off.
	closeFiles(stdinR, stdoutW, stderrW)

	if startErr != nil {
		cancel()
		closeFiles(stdinW, stdoutR, stderrR)
		return nil, fmt.Errorf("failed to start command: %w", startErr)
	}

	// Start a goroutine to wait for command completion
	stream.wg.Add(1)
	go func() {
		defer stream.wg.Done()
		defer close(stream.doneCh)

		err := cmd.Wait()

		// Mirror what exec.Cmd does with its own pipes: release the
		// parent's stdin write end as soon as the child is gone, so a
		// Write parked on a full stdin pipe (a grandchild holding it,
		// not reading) returns then rather than at Close.
		closeFiles(stream.stdin)
		ended := time.Now()
		stream.endedAt.Store(ended.UnixNano())
		// Wake a read that started while the command still ran.
		for _, f := range []*os.File{stream.stdout, stream.stderr} {
			_ = f.SetReadDeadline(ended.Add(outputIdleAfterExit))
		}

		stream.exitCodeMutex.Lock()
		defer stream.exitCodeMutex.Unlock()

		if err != nil {
			stream.exitErr = err
			if exitErr, ok := err.(*exec.ExitError); ok {
				if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
					// ExitStatus is -1 for a signalled process; report
					// it the way a shell does.
					if status.Signaled() {
						stream.exitCode = 128 + int(status.Signal())
					} else {
						stream.exitCode = status.ExitStatus()
					}
					return
				}
			}
			stream.exitCode = 1 // Default to 1 for errors
		} else {
			stream.exitCode = 0
		}
	}()

	return stream, nil
}

// Write sends data to the standard input of the process.
// It does not hold the mutex while writing: a process that is not
// reading stdin blocks the write, and Close, which unblocks it by
// closing stdin, must still be able to run.
func (s *ProcessExecStream) Write(p []byte) (n int, err error) {
	if s.closed.Load() {
		return 0, fmt.Errorf("exec stream is closed")
	}
	// A terminal turns Ctrl-D into end-of-input; a plain pipe would pass
	// it through as a byte the shell ignores. Only a lone Ctrl-D, which
	// is what a keypress sends, is translated.
	if s.tty && len(p) == 1 && p[0] == 0x04 {
		if err := s.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			return 0, err
		}
		return 1, nil
	}
	return s.stdin.Write(p)
}

// CloseStdin closes the write end of the process's stdin pipe.
func (s *ProcessExecStream) CloseStdin() error {
	if err := s.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

// Read reads data from the standard output of the process.
func (s *ProcessExecStream) Read(p []byte) (n int, err error) {
	if s.closed.Load() {
		return 0, fmt.Errorf("exec stream is closed")
	}

	n, err = s.readOutput(s.stdout, p)
	if err != nil {
		s.stdoutOnce.Do(func() { close(s.stdoutEnded) })
	}
	return n, err
}

// readOutput reads one of the output pipes, with the limits described at
// outputIdleAfterExit once the command has ended.
func (s *ProcessExecStream) readOutput(f *os.File, p []byte) (int, error) {
	ended := s.endedAt.Load()
	if ended == 0 {
		return f.Read(p)
	}
	limit := time.Unix(0, ended).Add(outputAfterExitLimit)
	if deadline := time.Now().Add(outputIdleAfterExit); deadline.Before(limit) {
		_ = f.SetReadDeadline(deadline)
		n, err := f.Read(p)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return n, io.EOF
		}
		return n, err
	}
	// Past the limit: take what is in the pipe and stop at the first read
	// that finds nothing.
	if s.pastLimit.Load() >= outputPastLimitMax {
		s.cutOff.Store(true)
		return 0, io.EOF
	}
	_ = f.SetReadDeadline(time.Now().Add(pastLimitPoll))
	n, err := f.Read(p)
	s.pastLimit.Add(int64(n))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return n, io.EOF
	}
	return n, err
}

type stderrReader struct{ s *ProcessExecStream }

// Read ends stderr only after stdout, so that a note on output cut off
// there still goes out.
func (r stderrReader) Read(p []byte) (int, error) {
	s := r.s
	n, err := s.readOutput(s.stderr, p)
	if err == nil || n > 0 {
		return n, err
	}
	select {
	case <-s.stdoutEnded:
	case <-s.ctx.Done():
	}
	if s.cutOff.Load() && s.cutOffTold.CompareAndSwap(false, true) {
		return copy(p, cutOffNote), nil
	}
	return 0, err
}

// Stderr provides access to the standard error stream of the process.
func (s *ProcessExecStream) Stderr() io.Reader {
	return stderrReader{s}
}

// ResizeTerminal resizes the terminal (if TTY was enabled).
// For processes, terminal resizing isn't typically supported through the Go API.
func (s *ProcessExecStream) ResizeTerminal(width, height uint32) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Load() {
		return fmt.Errorf("exec stream is closed")
	}

	// This is a stub - process TTY resizing requires additional platform-specific code
	s.logger.Warn("Terminal resize not supported for processes")
	return fmt.Errorf("terminal resize not supported for processes")
}

// Signal sends a signal to the process.
func (s *ProcessExecStream) Signal(sigName string) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Load() {
		return fmt.Errorf("exec stream is closed")
	}

	// Map signal name to syscall signal
	var sig syscall.Signal
	switch sigName {
	case "SIGINT":
		sig = syscall.SIGINT
	case "SIGTERM":
		sig = syscall.SIGTERM
	case "SIGKILL":
		sig = syscall.SIGKILL
	case "SIGHUP":
		sig = syscall.SIGHUP
	default:
		return fmt.Errorf("unknown signal: %s", sigName)
	}

	if s.cmd == nil || s.cmd.Process == nil {
		return fmt.Errorf("process not started")
	}

	return s.cmd.Process.Signal(sig)
}

// ExitCode blocks until the process completes, then returns its exit
// code. The wait is bounded by the stream's context, as Docker's is. It
// waits before taking exitCodeMutex: the goroutine that reaps the process
// needs that mutex to record the code.
func (s *ProcessExecStream) ExitCode() (int, error) {
	select {
	case <-s.doneCh:
	case <-s.ctx.Done():
		select {
		case <-s.doneCh:
		default:
			return 0, fmt.Errorf("process did not complete: %w", s.ctx.Err())
		}
	}

	s.exitCodeMutex.Lock()
	defer s.exitCodeMutex.Unlock()
	if s.exitErr != nil && s.exitCode == 0 {
		return s.exitCode, s.exitErr
	}
	return s.exitCode, nil
}

// Close terminates the exec session and releases resources.
func (s *ProcessExecStream) Close() error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.closed.Load() {
		return nil
	}

	// Mark as closed
	s.closed.Store(true)

	// Cancel context to stop the command
	s.cancel()

	// Close I/O pipes
	if s.stdin != nil {
		s.stdin.Close()
	}

	// Wait for all goroutines to finish
	s.wg.Wait()

	// The read ends are ours, not exec.Cmd's, so we release them here.
	// Any reader still blocked in Read is unblocked by this.
	closeFiles(s.stdout, s.stderr)

	return nil
}

// closeFiles closes every non-nil file, ignoring errors. Used for
// cleaning up pipe ends on setup failures and on Close.
func closeFiles(files ...*os.File) {
	for _, f := range files {
		if f != nil {
			f.Close()
		}
	}
}

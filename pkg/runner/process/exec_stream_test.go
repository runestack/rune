package process

import (
	"context"
	"io"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewProcessExecStream(t *testing.T) {
	// Skip if running in CI environment
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	// Create a logger
	logger := log.NewLogger()

	// Create the exec options with a simple command
	options := runner.ExecOptions{
		Command: []string{"echo", "Hello, World!"},
		Env:     map[string]string{"TEST_VAR": "test_value"},
	}

	// Create the exec stream
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)

	// Assert results
	assert.NoError(t, err)
	assert.NotNil(t, stream)

	// Read output
	buf := make([]byte, 100)
	n, err := stream.Read(buf)
	assert.NoError(t, err)
	assert.Greater(t, n, 0)
	assert.Contains(t, string(buf[:n]), "Hello, World!")

	// Close and cleanup
	err = stream.Close()
	assert.NoError(t, err)
}

// TestProcessExecStreamOutputSurvivesProcessExit is the regression
// test for output being lost when the process exits before the caller
// reads it.
//
// ProcessExecStream calls cmd.Wait in a background goroutine to track
// the exit code. When stdout came from cmd.StdoutPipe, that Wait
// closed the pipe the moment the process exited, so a short-lived
// command raced its own reader: Read returned "file already closed"
// and the output was gone. TestNewProcessExecStream hit this
// intermittently (reliably under GOMAXPROCS=1); here we wait for the
// process to exit *first*, so the read is exercised unconditionally.
func TestProcessExecStreamOutputSurvivesProcessExit(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	logger := log.NewLogger()
	options := runner.ExecOptions{
		Command: []string{"sh", "-c", "echo 'Hello, World!'; echo 'Error message' >&2"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)
	assert.NoError(t, err)
	defer stream.Close()

	// Wait for the process to fully exit — and with it, the background
	// cmd.Wait — before reading anything.
	require.Eventually(t, func() bool {
		_, err := stream.ExitCode()
		return err == nil
	}, 5*time.Second, 5*time.Millisecond, "process never reported an exit code")

	// Output written before exit must still be readable afterwards.
	buf := make([]byte, 100)
	n, err := stream.Read(buf)
	assert.NoError(t, err)
	assert.Contains(t, string(buf[:n]), "Hello, World!")

	errBuf := make([]byte, 100)
	n, err = stream.Stderr().Read(errBuf)
	assert.NoError(t, err)
	assert.Contains(t, string(errBuf[:n]), "Error message")

	// ...and once drained, the stream must still end. Nothing inherited
	// these descriptors from the command, so the child was the last
	// writer and its exit is a real EOF.
	_, err = stream.Read(buf)
	assert.ErrorIs(t, err, io.EOF)
}

// TestChildExitReleasesParkedStdinWrite pins the other half of pipe
// ownership: releasing the parent's stdin write end when the child exits.
//
// exec.Cmd used to do this for us — cmd.Wait closes the pipes it owns,
// which unparked any Write blocked on a full stdin pipe. Owning the pipes
// ourselves means we have to do it, and the first cut of that change did
// not: a parked Write held s.mutex forever, and Close, which needs the
// mutex before it can cancel and clean up, wedged behind it.
//
// Note what this does and does not pin. Child *exit* is what releases the
// write; Close does not, and cannot — it is stuck behind the same mutex.
// A live child that simply never drains stdin still wedges Close, on this
// code and on the code before it. That is a separate defect.
func TestChildExitReleasesParkedStdinWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	logger := log.NewLogger()
	// The child hands stdin to a grandchild and exits, so the pipe stays
	// open and the parked write cannot drain. It reports the grandchild's
	// pid on stdout so we can reap it — CommandContext kills only the
	// direct child, which by then is already gone. The sleep before exit
	// gives the writer below room to park first.
	options := runner.ExecOptions{
		Command: []string{"sh", "-c", "exec 3<&0; sleep 10 0<&3 & echo $!; sleep 1; exit 0"},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)
	require.NoError(t, err)
	defer stream.Close()

	pidBuf := make([]byte, 32)
	n, err := stream.Read(pidBuf)
	require.NoError(t, err)
	grandchild, err := strconv.Atoi(strings.TrimSpace(string(pidBuf[:n])))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(grandchild, syscall.SIGKILL) })

	// Park a write larger than the pipe buffer, so it blocks.
	writeDone, started := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(writeDone)
		close(started)
		_, _ = stream.Write(make([]byte, 1<<20))
	}()

	// Make sure the write has really parked, so the assertions below
	// cannot pass merely because the writer had not started yet. Nobody
	// reads stdin and the child lives 1s, so 200ms in it is still blocked.
	<-started
	select {
	case <-writeDone:
		t.Fatal("the write finished without anyone reading stdin; it never parked")
	case <-time.After(200 * time.Millisecond):
	}

	// The child's exit must release the parked write. This is the
	// assertion that actually pins the fix.
	// Bounded well inside the grandchild's 10s: its own exit would also
	// release the write, and must not be what passes this test.
	select {
	case <-writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("parked stdin write was never released after the child exited")
	}

	// And Close must not wedge behind it.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		_ = stream.Close()
	}()

	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close wedged behind a write parked on a full stdin pipe")
	}
}

func TestProcessExecStreamExitCode(t *testing.T) {
	// Skip if running in CI environment
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	// Create a logger
	logger := log.NewLogger()

	// Create the exec options with a simple command that exits with code 0
	options := runner.ExecOptions{
		Command: []string{"true"},
	}

	// Create the exec stream
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)
	assert.NoError(t, err)

	// Wait for the process to complete
	time.Sleep(100 * time.Millisecond)

	// Check exit code
	exitCode, err := stream.ExitCode()
	assert.NoError(t, err)
	assert.Equal(t, 0, exitCode)

	// Close and cleanup
	err = stream.Close()
	assert.NoError(t, err)
}

func TestProcessExecStreamExitCodeError(t *testing.T) {
	// Skip if running in CI environment
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	// Create a logger
	logger := log.NewLogger()

	// Create the exec options with a simple command that exits with non-zero code
	options := runner.ExecOptions{
		Command: []string{"false"},
	}

	// Create the exec stream
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)
	assert.NoError(t, err)

	// ExitCode waits for the process; no sleep needed.
	exitCode, err := stream.ExitCode()
	assert.NoError(t, err) // No error, but non-zero exit code
	assert.Equal(t, 1, exitCode)

	// Close and cleanup
	err = stream.Close()
	assert.NoError(t, err)
}

func TestProcessExecStreamSignal(t *testing.T) {
	// Skip if running in CI environment
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	// Create a logger
	logger := log.NewLogger()

	// Create the exec options with a command that sleeps
	options := runner.ExecOptions{
		Command: []string{"sleep", "10"},
	}

	// Create the exec stream
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)
	assert.NoError(t, err)

	// Send SIGTERM to the process
	err = stream.Signal("SIGTERM")
	assert.NoError(t, err)

	// Wait a moment for the signal to be processed
	time.Sleep(100 * time.Millisecond)

	// The process should be terminated, so exit code should be available
	_, err = stream.ExitCode()
	assert.NoError(t, err) // No error because the process is done

	// Close and cleanup
	err = stream.Close()
	assert.NoError(t, err)
}

func TestProcessExecStreamStderr(t *testing.T) {
	// Skip if running in CI environment
	if testing.Short() {
		t.Skip("Skipping test in short mode")
	}

	// Create a logger
	logger := log.NewLogger()

	// Create the exec options with a command that writes to stderr
	options := runner.ExecOptions{
		Command: []string{"sh", "-c", "echo 'Error message' >&2"},
	}

	// Create the exec stream
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := NewProcessExecStream(ctx, "test-instance", options, logger)
	assert.NoError(t, err)

	// Get stderr reader
	stderrReader := stream.Stderr()
	assert.NotNil(t, stderrReader)

	// Read from stderr
	buf := make([]byte, 100)
	n, err := stderrReader.Read(buf)
	assert.NoError(t, err)
	assert.Greater(t, n, 0)
	assert.Contains(t, string(buf[:n]), "Error message")

	// Wait for the process to complete
	time.Sleep(100 * time.Millisecond)

	// Close and cleanup
	err = stream.Close()
	assert.NoError(t, err)
}

// A process killed by a signal reports 128+signal, as a shell does, not
// the -1 Go gives for "no exit status".
func TestProcessExecStreamSignalledExitCode(t *testing.T) {
	stream, err := NewProcessExecStream(context.Background(), "test-instance",
		runner.ExecOptions{Command: []string{"sh", "-c", "kill -9 $$"}}, log.NewLogger())
	require.NoError(t, err)
	defer stream.Close()
	code, err := stream.ExitCode()
	require.NoError(t, err)
	assert.Equal(t, 137, code)
}

// Without a PTY, Ctrl-D in a --tty session has to end the input, or an
// interactive shell never sees end-of-file.
func TestProcessExecStreamCtrlDEndsInputInTTY(t *testing.T) {
	stream, err := NewProcessExecStream(context.Background(), "test-instance",
		runner.ExecOptions{Command: []string{"cat"}, TTY: true}, log.NewLogger())
	require.NoError(t, err)
	defer stream.Close()
	_, err = stream.Write([]byte{0x04})
	require.NoError(t, err)
	done := make(chan struct{})
	go func() { _, _ = stream.ExitCode(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cat did not see end-of-input after Ctrl-D")
	}
}

// Outside a terminal, 0x04 is just data.
func TestProcessExecStreamCtrlDIsDataWithoutTTY(t *testing.T) {
	stream, err := NewProcessExecStream(context.Background(), "test-instance",
		runner.ExecOptions{Command: []string{"sh", "-c", "head -c 1 | od -An -tx1"}}, log.NewLogger())
	require.NoError(t, err)
	defer stream.Close()
	_, err = stream.Write([]byte{0x04})
	require.NoError(t, err)
	out, _ := io.ReadAll(stream)
	assert.Contains(t, string(out), "04")
}

// A process that never reads stdin blocks Write. Close must still run.
func TestProcessExecStreamBlockedWriteDoesNotWedgeClose(t *testing.T) {
	stream, err := NewProcessExecStream(context.Background(), "test-instance",
		runner.ExecOptions{Command: []string{"sleep", "30"}}, log.NewLogger())
	require.NoError(t, err)
	go func() { _, _ = stream.Write(make([]byte, 1<<20)) }() // larger than the pipe buffer
	time.Sleep(100 * time.Millisecond)
	closed := make(chan struct{})
	go func() { _ = stream.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close is stuck behind a blocked Write")
	}
}

// A command that reads its input to the end answers only once stdin is
// closed, and its output and exit code still arrive after that.
func TestProcessExecStream_CloseStdinEndsInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stream, err := NewProcessExecStream(ctx, "test", runner.ExecOptions{
		Command: []string{"sh", "-c", "wc -c; exit 3"},
	}, log.NewLogger())
	require.NoError(t, err)
	defer stream.Close()

	_, err = stream.Write([]byte("hello\n"))
	require.NoError(t, err)
	require.NoError(t, stream.CloseStdin())
	require.NoError(t, stream.CloseStdin(), "closing twice is harmless")

	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(stream)
		out <- string(b)
	}()
	select {
	case got := <-out:
		require.Equal(t, "6", strings.TrimSpace(got))
	case <-time.After(10 * time.Second):
		t.Fatal("the command never saw the end of its input")
	}
	code, err := stream.ExitCode()
	require.NoError(t, err)
	require.Equal(t, 3, code)
}

// A child left running in the background keeps the output pipe open. The
// stream still ends soon after the command does.
func TestProcessExecStream_OutputEndsAfterExit(t *testing.T) {
	stream := startProcess(t, "sleep 30 & echo hi; exit 3")
	got, code := readAllWithin(t, stream, 10*time.Second)
	require.Equal(t, "hi\n", got)
	require.Equal(t, 3, code)
}

// What is already in the pipe still arrives, however slow the reader.
func TestProcessExecStream_SlowReaderGetsAllOutput(t *testing.T) {
	stream := startProcess(t, "head -c 16000 /dev/zero; exit 3")
	select {
	case <-stream.doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not end")
	}
	time.Sleep(3 * outputIdleAfterExit / 2)
	got, code := readAllWithin(t, stream, 10*time.Second)
	require.Len(t, got, 16000)
	require.Equal(t, 3, code)
}

// Output already in the pipe when the limit passes still arrives.
func TestProcessExecStream_OutputInPipeAtLimitArrives(t *testing.T) {
	setOutputLimits(t, 500*time.Millisecond, outputPastLimitMax)
	stream := startProcess(t, "head -c 16000 /dev/zero; exit 3")
	select {
	case <-stream.doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not end")
	}
	time.Sleep(time.Second)
	got, code := readAllWithin(t, stream, 10*time.Second)
	require.Len(t, got, 16000)
	require.Equal(t, 3, code)
}

// A child that keeps writing can't hold the stream open, and the cut-off
// is reported on stderr.
func TestProcessExecStream_OutputCutOffIsReported(t *testing.T) {
	setOutputLimits(t, 300*time.Millisecond, 4096)
	stream := startProcess(t, "yes & exit 3")
	stderr := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(stream.Stderr())
		stderr <- string(b)
	}()
	_, code := readAllWithin(t, stream, 10*time.Second)
	require.Equal(t, 3, code)
	select {
	case got := <-stderr:
		require.Equal(t, cutOffNote, got)
	case <-time.After(5 * time.Second):
		t.Fatal("stderr never ended")
	}
}

func setOutputLimits(t *testing.T, limit time.Duration, pastLimitMax int64) {
	oldLimit, oldMax := outputAfterExitLimit, outputPastLimitMax
	outputAfterExitLimit, outputPastLimitMax = limit, pastLimitMax
	t.Cleanup(func() { outputAfterExitLimit, outputPastLimitMax = oldLimit, oldMax })
}

func startProcess(t *testing.T, script string) *ProcessExecStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	stream, err := NewProcessExecStream(ctx, "test", runner.ExecOptions{
		Command: []string{"sh", "-c", script},
	}, log.NewLogger())
	require.NoError(t, err)
	t.Cleanup(func() { stream.Close() })
	return stream
}

func readAllWithin(t *testing.T, stream *ProcessExecStream, limit time.Duration) (string, int) {
	t.Helper()
	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(stream)
		out <- string(b)
	}()
	select {
	case got := <-out:
		code, err := stream.ExitCode()
		require.NoError(t, err)
		return got, code
	case <-time.After(limit):
		t.Fatal("the output never ended")
		return "", 0
	}
}

package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockDockerClient is a mock implementation of the Docker client
type MockDockerClient struct {
	mock.Mock
}

func (m *MockDockerClient) ContainerExecCreate(ctx context.Context, containerID string, config container.ExecOptions) (container.ExecCreateResponse, error) {
	args := m.Called(ctx, containerID, config)
	return container.ExecCreateResponse{ID: args.String(0)}, args.Error(1)
}

func (m *MockDockerClient) ContainerExecAttach(ctx context.Context, execID string, config container.ExecStartOptions) (types.HijackedResponse, error) {
	args := m.Called(ctx, execID, config)
	return types.HijackedResponse{}, args.Error(0)
}

func (m *MockDockerClient) ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error) {
	args := m.Called(ctx, execID)
	return container.ExecInspect{
		ExitCode: args.Int(0),
		Running:  args.Bool(1),
	}, args.Error(2)
}

func (m *MockDockerClient) ContainerExecResize(ctx context.Context, execID string, options container.ResizeOptions) error {
	args := m.Called(ctx, execID, options)
	return args.Error(0)
}

// Modified implementation to avoid starting IO copying
func newTestDockerExecStream(
	ctx context.Context,
	cli DockerClient,
	containerID string,
	instanceID string,
	options runner.ExecOptions,
	logger log.Logger,
) (*DockerExecStream, error) {
	// Create cancellable context
	execCtx, cancel := context.WithCancel(ctx)

	// Create the exec stream without starting IO
	r, w := io.Pipe()

	return &DockerExecStream{
		cli:           cli,
		execID:        "exec123", // Mock ID
		containerID:   containerID,
		instanceID:    instanceID,
		logger:        logger.WithComponent("docker-exec-stream"),
		ctx:           execCtx,
		cancel:        cancel,
		stdout:        &readWritePipe{reader: r, writer: w},
		stderr:        &readWritePipe{reader: r, writer: w},
		tty:           options.TTY,
		mutex:         sync.Mutex{},
		exitCodeMutex: sync.Mutex{},
	}, nil
}

func TestNewDockerExecStream(t *testing.T) {
	// Create a mock Docker client
	mockClient := new(MockDockerClient)

	// Create a logger
	logger := log.NewLogger()

	// Create the exec options
	options := runner.ExecOptions{
		Command: []string{"ls", "-la"},
		Env:     map[string]string{"FOO": "bar"},
		TTY:     true,
	}

	// Create the exec stream using our test implementation
	stream, err := newTestDockerExecStream(context.Background(), mockClient, "container123", "instance123", options, logger)

	// Assert results
	assert.NoError(t, err)
	assert.NotNil(t, stream)
}

func TestDockerExecStreamExitCode(t *testing.T) {
	// Create a mock Docker client
	mockClient := new(MockDockerClient)

	// Set up the mock expectations for inspect
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").
		Return(0, false, nil) // exit code 0, not running, no error

	// Create a minimal exec stream for testing
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := &DockerExecStream{
		cli:           mockClient,
		execID:        "exec123",
		ctx:           ctx,
		cancel:        cancel,
		logger:        log.NewLogger(),
		stdout:        &readWritePipe{reader: r, writer: w},
		stderr:        &readWritePipe{reader: r, writer: w},
		mutex:         sync.Mutex{},
		exitCodeMutex: sync.Mutex{},
	}

	// Get the exit code
	exitCode, err := stream.ExitCode()

	// Assert results
	assert.NoError(t, err)
	assert.Equal(t, 0, exitCode)

	// Verify mock was called
	mockClient.AssertExpectations(t)
}

func TestDockerExecStreamRunningThenContextCancelled(t *testing.T) {
	// Create a mock Docker client
	mockClient := new(MockDockerClient)

	// The process never finishes — every inspect reports it running.
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").
		Return(0, true, nil) // exit code 0, still running, no error

	// Create a minimal exec stream for testing, without starting IO copying
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())

	stream := &DockerExecStream{
		cli:           mockClient,
		execID:        "exec123",
		ctx:           ctx,
		cancel:        cancel,
		logger:        log.NewLogger(),
		stdout:        &readWritePipe{reader: r, writer: w},
		stderr:        &readWritePipe{reader: r, writer: w},
		mutex:         sync.Mutex{},
		exitCodeMutex: sync.Mutex{},
	}

	// ExitCode blocks while the process runs; cancelling the context
	// (as a probe timeout would) must unblock it with an error rather
	// than hang forever.
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	exitCode, err := stream.ExitCode()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "did not complete")
	assert.Equal(t, 0, exitCode)
}

func TestDockerExecStreamRunningThenCompletes(t *testing.T) {
	// Create a mock Docker client
	mockClient := new(MockDockerClient)

	// First inspect: still running. Subsequent inspects: completed.
	// ExitCode must wait through the "running" phase and return the
	// real exit code once the process finishes.
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").
		Return(0, true, nil).Once()
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").
		Return(0, false, nil)

	// Create a minimal exec stream for testing, without starting IO copying
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := &DockerExecStream{
		cli:           mockClient,
		execID:        "exec123",
		ctx:           ctx,
		cancel:        cancel,
		logger:        log.NewLogger(),
		stdout:        &readWritePipe{reader: r, writer: w},
		stderr:        &readWritePipe{reader: r, writer: w},
		mutex:         sync.Mutex{},
		exitCodeMutex: sync.Mutex{},
	}

	exitCode, err := stream.ExitCode()

	assert.NoError(t, err)
	assert.Equal(t, 0, exitCode)

	// Verify mock was called
	mockClient.AssertExpectations(t)
}

// TestDockerExecStreamCloseUnblocksUnreadOutput is the regression guard for the
// exec-probe "stuck Starting" deadlock. A health probe runs a command, calls
// ExitCode(), then Close() — it never Read()s the output. startIOCopy copies the
// command's stdout into an unbuffered io.Pipe, so when the command prints
// anything (redis-cli ping → "PONG"), stdcopy.StdCopy blocks forever on the
// unread pipe write. Close() must close the pipes BEFORE wg.Wait(), or it
// deadlocks against that goroutine and the probe's Execute never returns.
func TestDockerExecStreamCloseUnblocksUnreadOutput(t *testing.T) {
	mockClient := new(MockDockerClient)
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").
		Return(0, false, nil)

	// One stdcopy stdout frame carrying output nobody will Read().
	payload := []byte("PONG\n")
	frame := make([]byte, 8+len(payload))
	frame[0] = 1 // stdcopy stdout stream type
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)

	// hijackedResp.Close() closes Conn; a net.Pipe end is a real net.Conn.
	srv, cli := net.Pipe()
	defer srv.Close()

	r, w := io.Pipe()
	er, ew := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	s := &DockerExecStream{
		cli:           mockClient,
		execID:        "exec123",
		ctx:           ctx,
		cancel:        cancel,
		logger:        log.NewLogger(),
		hijackedResp:  types.HijackedResponse{Conn: cli, Reader: bufio.NewReader(bytes.NewReader(frame))},
		stdout:        &readWritePipe{reader: r, writer: w},
		stderr:        &readWritePipe{reader: er, writer: ew},
		mutex:         sync.Mutex{},
		exitCodeMutex: sync.Mutex{},
	}

	s.startIOCopy()
	// Give StdCopy time to read the frame and park on the unread pipe write.
	time.Sleep(100 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		_ = s.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() deadlocked: IO goroutine parked on a pipe write nobody reads")
	}
}

func TestDockerExecStreamResizeTerminal(t *testing.T) {
	// Create a mock Docker client
	mockClient := new(MockDockerClient)

	// Set up the mock expectations
	mockClient.On("ContainerExecResize", mock.Anything, "exec123", mock.Anything).
		Return(nil)

	// Create a minimal exec stream for testing
	stream := &DockerExecStream{
		cli:    mockClient,
		execID: "exec123",
		ctx:    context.Background(),
		logger: log.NewLogger(),
		tty:    true, // needs to be true for resize to work
	}

	// Resize the terminal
	err := stream.ResizeTerminal(80, 24)

	// Assert results
	assert.NoError(t, err)

	// Verify mock was called with correct parameters
	mockClient.AssertCalled(t, "ContainerExecResize", mock.Anything, "exec123",
		container.ResizeOptions{Width: 80, Height: 24})
}

func TestDockerExecStreamSignalNonTTY(t *testing.T) {
	// Test only the non-TTY case which doesn't access hijackedResp
	stream := &DockerExecStream{
		tty:    false,
		logger: log.NewLogger(),
		mutex:  sync.Mutex{},
	}

	// When TTY is false, all signals should be not supported
	err := stream.Signal("SIGTERM")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not supported")
}

func TestExecStream(t *testing.T) {
	// This is a simple test that validates the Reader interface was properly defined
	// We use a type assertion to confirm that DockerExecStream implements the runner.ExecStream interface
	var _ runner.ExecStream = (*DockerExecStream)(nil)

	// We can also create a minimal implementation to satisfy the interface
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()

	stream := &DockerExecStream{
		cli:    new(MockDockerClient),
		execID: "test-exec",
		logger: log.NewLogger(),
		stdout: &readWritePipe{reader: r, writer: w},
		stderr: &readWritePipe{reader: r, writer: w},
	}

	// Verify it implements the required methods
	assert.NotNil(t, stream)
	assert.Implements(t, (*runner.ExecStream)(nil), stream)
}

// A process that never reads stdin blocks Write. Close must still run,
// since closing the connection is what unblocks the write.
func TestDockerExecStream_BlockedWriteDoesNotWedgeClose(t *testing.T) {
	conn, peer := net.Pipe() // writes block until the peer reads; nobody does
	defer peer.Close()
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	stream := &DockerExecStream{
		ctx:          ctx,
		cancel:       cancel,
		logger:       log.NewLogger(),
		hijackedResp: types.HijackedResponse{Conn: conn},
		stdout:       &readWritePipe{reader: r, writer: w},
		stderr:       &readWritePipe{reader: r, writer: w},
	}

	writeErr := make(chan error, 1)
	go func() {
		_, err := stream.Write([]byte("stdin nobody reads"))
		writeErr <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the write block

	closed := make(chan struct{})
	go func() {
		_ = stream.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close is stuck behind a blocked Write")
	}
	select {
	case err := <-writeErr:
		assert.Error(t, err, "the blocked write fails once the connection closes")
	case <-time.After(2 * time.Second):
		t.Fatal("Write still blocked after Close")
	}
}

// Closing the stream cancels its context. A later ExitCode must still
// report the real exit code, not 0.
func TestDockerExecStream_ExitCodeAfterClose(t *testing.T) {
	mockClient := new(MockDockerClient)
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").Return(3, false, nil)
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	conn, peer := net.Pipe()
	defer peer.Close()
	stream := &DockerExecStream{
		cli:          mockClient,
		execID:       "exec123",
		ctx:          ctx,
		cancel:       cancel,
		logger:       log.NewLogger(),
		hijackedResp: types.HijackedResponse{Conn: conn},
		stdout:       &readWritePipe{reader: r, writer: w},
		stderr:       &readWritePipe{reader: r, writer: w},
	}
	require.NoError(t, stream.Close())

	code, err := stream.ExitCode()
	require.NoError(t, err)
	assert.Equal(t, 3, code)
}

// One failed inspect must not answer every later call.
func TestDockerExecStream_ExitCodeRecoversFromTransientInspectError(t *testing.T) {
	mockClient := new(MockDockerClient)
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").Return(0, false, errors.New("daemon busy")).Once()
	mockClient.On("ContainerExecInspect", mock.Anything, "exec123").Return(5, false, nil)
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &DockerExecStream{
		cli: mockClient, execID: "exec123", ctx: ctx, cancel: cancel, logger: log.NewLogger(),
		stdout: &readWritePipe{reader: r, writer: w}, stderr: &readWritePipe{reader: r, writer: w},
	}
	_, err := stream.ExitCode()
	require.Error(t, err)
	code, err := stream.ExitCode()
	require.NoError(t, err)
	assert.Equal(t, 5, code)
}

package cmd

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	apiservice "github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// waitAPI is the API the CLI's waits talk to: the real service and instance
// handlers on a loopback port, over a fake orchestrator and a test store.
type waitAPI struct {
	orch   *orchestrator.FakeOrchestrator
	st     *store.TestStore
	srv    *grpc.Server
	client *client.Client
}

func newWaitAPI(t *testing.T) *waitAPI {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	api := &waitAPI{orch: orchestrator.NewFakeOrchestrator(), st: store.NewTestStore(), srv: grpc.NewServer()}
	logger := log.NewTestLogger()
	// No live status: the stored one is what the waits see.
	tr := runner.NewTestRunner()
	tr.ErrorToReturn = errors.New("no runner in this test")
	generated.RegisterServiceServiceServer(api.srv, apiservice.NewServiceService(api.st, api.orch, nil, logger))
	generated.RegisterInstanceServiceServer(api.srv, apiservice.NewInstanceService(api.st, manager.NewTestRunnerManager(tr), logger))
	go func() { _ = api.srv.Serve(lis) }()
	t.Cleanup(api.srv.Stop)

	api.client, err = client.NewClient(&client.ClientOptions{
		Address: lis.Addr().String(), DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second, Logger: logger,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = api.client.Close() })
	return api
}

const waitNS = "prod"

func (a *waitAPI) service(scale int, mutate ...func(*types.Service)) {
	svc := &types.Service{ID: "web-id", Name: "web", Namespace: waitNS, Scale: scale}
	for _, m := range mutate {
		m(svc)
	}
	a.orch.AddService(svc)
}

// instances stores the service's instances where both the orchestrator and
// the store list them.
func (a *waitAPI) instances(t *testing.T, insts ...*types.Instance) {
	t.Helper()
	for _, inst := range insts {
		a.orch.AddInstance(inst)
		require.NoError(t, a.st.Create(context.Background(), types.ResourceTypeInstance, waitNS, inst.ID, inst))
	}
}

func waitInst(name string, status types.InstanceStatus, gen int64) *types.Instance {
	return &types.Instance{ID: name + "-id", Name: name, Namespace: waitNS, ServiceID: "web-id", ServiceName: "web",
		Status: status, Metadata: &types.InstanceMetadata{ServiceGeneration: gen}}
}

func running(n int, gen int64) []*types.Instance {
	var out []*types.Instance
	for i := range n {
		out = append(out, waitInst("web-"+string(rune('0'+i)), types.InstanceStatusRunning, gen))
	}
	return out
}

func (a *waitAPI) operation(id string, target int, status types.ScalingOperationStatus, mutate ...func(*types.ScalingOperation)) {
	op := &types.ScalingOperation{ID: id, Namespace: waitNS, ServiceName: "web", ServiceID: "web-id",
		TargetScale: target, Status: status}
	for _, m := range mutate {
		m(op)
	}
	a.orch.SetScalingOperation(op)
}

// exitCode is the status `rune` exits with for err (see Execute).
func exitCode(err error) int {
	var exit *client.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return 1
}

func lastLine(out *bytes.Buffer) string {
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (a *waitAPI) scaleWait(t *testing.T, target int, timeout time.Duration, opts ...waitOptions) (string, string, error) {
	t.Helper()
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var opt waitOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	err := waitForScalingComplete(a.client, ctx, "web", waitNS, target, "op", newPhaseRendererFor("Scaling", target, &out, false), opt)
	return out.String(), lastLine(&out), err
}

func (a *waitAPI) restartWait(t *testing.T, scale int, timeout time.Duration) (string, string, error) {
	t.Helper()
	var out bytes.Buffer
	err := waitForRestartComplete(a.client, "web", waitNS, 2, scale, timeout, newPhaseRendererFor("Restarting", scale, &out, false))
	return out.String(), lastLine(&out), err
}

// Deadlines leave several server ticks (1 s apart) of room: these run in
// parallel, under -race, on busy runners.
const (
	shortWait = 5 * time.Second
	longWait  = 20 * time.Second
)

func TestScaleWait(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, running(3, 1)...)
		api.operation("op", 3, types.ScalingOperationStatusCompleted)
		out, last, err := api.scaleWait(t, 3, longWait)
		require.NoError(t, err)
		assert.Contains(t, out, "3/3 ready")
		assert.Contains(t, last, "scaling: complete in")
		assert.Equal(t, 0, exitCode(err))
	})
	t.Run("progresses to done", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, append(running(2, 1), waitInst("web-2", types.InstanceStatusPending, 1))...)
		api.operation("op", 3, types.ScalingOperationStatusInProgress)
		time.AfterFunc(1500*time.Millisecond, func() {
			api.orch.AddInstance(waitInst("web-2", types.InstanceStatusRunning, 1))
			api.operation("op", 3, types.ScalingOperationStatusCompleted)
		})
		out, last, err := api.scaleWait(t, 3, longWait)
		require.NoError(t, err)
		assert.Contains(t, out, "2/3 ready, 1 pending")
		assert.Contains(t, out, "3/3 ready")
		assert.Contains(t, last, "scaling: complete in")
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, append(running(2, 1), waitInst("web-2", types.InstanceStatusPending, 1))...)
		api.operation("op", 3, types.ScalingOperationStatusInProgress)
		_, last, err := api.scaleWait(t, 3, shortWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timeout (target scale 3; running=2 pending=1")
		assert.Contains(t, last, "scaling: failed in timeout")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("scaled to another number", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(5)
		api.instances(t, running(5, 1)...)
		api.operation("op", 3, types.ScalingOperationStatusCompleted)
		_, last, err := api.scaleWait(t, 3, longWait)
		require.EqualError(t, err, "scaling web to 3 stopped: the scale was changed to 5 by another request")
		assert.Contains(t, last, "scaling: failed in scaling web to 3 stopped: the scale was changed to 5")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("stopped meanwhile", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, append(running(2, 1), waitInst("web-2", types.InstanceStatusPending, 1))...)
		api.operation("op", 3, types.ScalingOperationStatusInProgress)
		time.AfterFunc(1500*time.Millisecond, func() {
			api.operation("op", 3, types.ScalingOperationStatusCancelled, func(op *types.ScalingOperation) {
				op.SupersededBy, op.FailureReason = "stop", "superseded by a later request to scale to 0"
			})
			api.operation("stop", 0, types.ScalingOperationStatusInProgress)
			api.service(0)
		})
		out, last, err := api.scaleWait(t, 3, longWait)
		require.EqualError(t, err, "scaling web to 3 stopped: superseded by a later request to scale to 0")
		assert.Contains(t, out, "2/3 ready, 1 pending", "it was waiting before the stop")
		assert.Contains(t, last, "scaling: failed in scaling web to 3 stopped: superseded")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("superseded by the same scale", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, running(3, 1)...)
		api.operation("op", 3, types.ScalingOperationStatusCancelled, func(op *types.ScalingOperation) {
			op.SupersededBy, op.FailureReason = "again", "superseded by a later request to scale to 3"
		})
		api.operation("again", 3, types.ScalingOperationStatusCompleted)
		_, last, err := api.scaleWait(t, 3, longWait)
		require.NoError(t, err, "the later request carries it on")
		assert.Contains(t, last, "scaling: complete in")
		assert.Equal(t, 0, exitCode(err))
	})
	t.Run("the request fails", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, running(1, 1)...)
		api.operation("op", 3, types.ScalingOperationStatusFailed, func(op *types.ScalingOperation) {
			op.FailureReason = "no node has room"
		})
		_, last, err := api.scaleWait(t, 3, longWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no node has room")
		assert.Contains(t, last, "scaling: failed in")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("an instance fails", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		stalled := waitInst("web-2", types.InstanceStatusStalled, 1)
		stalled.StatusMessage = "image not found"
		api.instances(t, append(running(2, 1), stalled)...)
		api.operation("op", 3, types.ScalingOperationStatusInProgress)
		_, last, err := api.scaleWait(t, 3, longWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stalled instance(s) (target scale 3; running=2 pending=0 failed=0 stalled=1")
		assert.Contains(t, err.Error(), "web-2 [Stalled]")
		assert.Contains(t, last, "scaling: failed in 1 stalled")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("no progress while an instance fails", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, append(running(2, 1), waitInst("web-2", types.InstanceStatusFailed, 1))...)
		api.operation("op", 3, types.ScalingOperationStatusInProgress)
		_, last, err := api.scaleWait(t, 3, longWait, waitOptions{noProgressTimeout: 1500 * time.Millisecond})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no progress while instances are failing (target scale 3; running=2 pending=0 failed=1")
		assert.Contains(t, last, "scaling: failed in no progress")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("the connection drops", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(3)
		api.instances(t, append(running(2, 1), waitInst("web-2", types.InstanceStatusPending, 1))...)
		api.operation("op", 3, types.ScalingOperationStatusInProgress)
		time.AfterFunc(2500*time.Millisecond, api.srv.Stop)
		out, last, err := api.scaleWait(t, 3, longWait)
		require.Error(t, err)
		assert.Contains(t, out, "2/3 ready, 1 pending", "the stream was open before the drop")
		assert.Contains(t, err.Error(), "scaling error: Stream error")
		assert.Contains(t, last, "scaling: failed in Stream error")
		assert.Equal(t, 1, exitCode(err))
	})
}

// `rune stop` is the scale wait with target 0.
func TestStopWait(t *testing.T) {
	t.Parallel()
	t.Run("success, with finished instances left over", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(0)
		api.instances(t, waitInst("web-0", types.InstanceStatusStopped, 1), waitInst("web-1", types.InstanceStatusFailed, 1))
		api.operation("op", 0, types.ScalingOperationStatusCompleted)
		_, last, err := api.scaleWait(t, 0, longWait)
		require.NoError(t, err, "stopped and failed records awaiting collection don't hold it up")
		assert.Contains(t, last, "scaling: complete in")
		assert.Equal(t, 0, exitCode(err))
	})
	t.Run("waits for an instance still terminating", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(0)
		api.instances(t, waitInst("web-0", types.InstanceStatusTerminating, 1))
		api.operation("op", 0, types.ScalingOperationStatusCompleted)
		_, last, err := api.scaleWait(t, 0, shortWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timeout (target scale 0; running=0 pending=0 failed=0 stalled=0 terminating=1")
		assert.Contains(t, last, "scaling: failed in timeout")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("waits for an instance still initializing", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(0)
		api.instances(t, waitInst("web-0", types.InstanceStatusInitializing, 1))
		api.operation("op", 0, types.ScalingOperationStatusCompleted)
		_, last, err := api.scaleWait(t, 0, shortWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timeout (target scale 0; running=0 pending=1")
		assert.Contains(t, last, "scaling: failed in timeout")
	})
}

func TestRestartWait(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, running(2, 2)...)
		out, last, err := api.restartWait(t, 2, longWait)
		require.NoError(t, err)
		assert.Contains(t, out, "2/2 ready")
		assert.Contains(t, last, "restarting: complete in")
		assert.Equal(t, 0, exitCode(err))
	})
	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, waitInst("web-0", types.InstanceStatusRunning, 2), waitInst("web-1", types.InstanceStatusRunning, 1))
		out, last, err := api.restartWait(t, 2, 3*time.Second)
		require.Error(t, err)
		assert.Contains(t, out, "1/2 ready, 1 pending", "it saw the old instance")
		assert.Contains(t, err.Error(), "timed out after 3s waiting for restart to complete")
		assert.Contains(t, err.Error(), "rune get instances -n prod")
		assert.Contains(t, last, "restarting: failed in timeout")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("a replacement is unhealthy", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, waitInst("web-0", types.InstanceStatusRunning, 2), waitInst("web-1", types.InstanceStatusFailed, 2))
		out, last, err := api.restartWait(t, 2, 3*time.Second)
		require.Error(t, err)
		assert.Contains(t, out, "replacement instance(s) unhealthy: web-1 (Failed)")
		assert.Contains(t, err.Error(), "timed out after 3s waiting for restart to complete; problem instances: web-1 (Failed)")
		assert.Contains(t, last, "restarting: failed in timeout")
	})
	t.Run("an old instance is still draining", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, append(running(2, 2), waitInst("web-old", types.InstanceStatusTerminating, 1))...)
		out, last, err := api.restartWait(t, 2, 3*time.Second)
		require.Error(t, err, "not done while the old one is still there")
		assert.Contains(t, out, "2/2 ready, 1 pending")
		assert.Contains(t, last, "restarting: failed in timeout")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("scaled to another number", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, running(1, 2)...)
		time.AfterFunc(1500*time.Millisecond, func() { api.service(1) })
		out, last, err := api.restartWait(t, 2, longWait)
		require.NoError(t, err)
		assert.Contains(t, out, "1/2 ready", "it waited for 2 first")
		assert.Contains(t, out, "web was scaled to 1 while it restarted; waiting for 1")
		assert.Contains(t, out, "1/1 ready")
		assert.Contains(t, last, "restarting: complete in")
		assert.Equal(t, 0, exitCode(err))
	})
	t.Run("stopped meanwhile", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, waitInst("web-0", types.InstanceStatusRunning, 1))
		time.AfterFunc(1500*time.Millisecond, func() { api.service(0) })
		out, last, err := api.restartWait(t, 2, longWait)
		require.EqualError(t, err, "restart of web ended: the service was stopped while it restarted — run `rune restart web -n prod` to start it")
		assert.Contains(t, out, "0/2 ready, 1 pending", "it was waiting before the stop")
		assert.Contains(t, last, "restarting: failed in stopped")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("superseded by a later restart", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, running(2, 3)...)
		_, last, err := api.restartWait(t, 2, longWait)
		require.NoError(t, err, "instances of a later template count")
		assert.Contains(t, last, "restarting: complete in")
		assert.Equal(t, 0, exitCode(err))
	})
	t.Run("an instance fails", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, waitInst("web-0", types.InstanceStatusRunning, 2), waitInst("web-1", types.InstanceStatusStalled, 1))
		_, last, err := api.restartWait(t, 2, longWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "restart cannot proceed: web-1 (Stalled) used up its create attempts")
		assert.Contains(t, last, "restarting: failed in stalled")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("the update stalls", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2, func(s *types.Service) {
			s.StatusReason, s.StatusMessage = types.ServiceReasonUpdateStalled, "web-1 keeps crashing"
		})
		api.instances(t, waitInst("web-0", types.InstanceStatusRunning, 2), waitInst("web-1", types.InstanceStatusRunning, 1))
		_, last, err := api.restartWait(t, 2, longWait)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "restart stalled: web-1 keeps crashing")
		assert.Contains(t, last, "restarting: failed in stalled")
		assert.Equal(t, 1, exitCode(err))
	})
	t.Run("the connection drops", func(t *testing.T) {
		t.Parallel()
		api := newWaitAPI(t)
		api.service(2)
		api.instances(t, waitInst("web-0", types.InstanceStatusRunning, 2), waitInst("web-1", types.InstanceStatusRunning, 1))
		time.AfterFunc(500*time.Millisecond, func() {
			api.srv.Stop()
			// Converged after the drop: a wait that still saw the server
			// would finish.
			api.service(1)
			_ = api.st.Delete(context.Background(), types.ResourceTypeInstance, waitNS, "web-1-id")
		})
		out, last, err := api.restartWait(t, 2, 3*time.Second)
		require.Error(t, err)
		assert.Contains(t, out, "1/2 ready, 1 pending", "it saw the server before the drop")
		assert.Contains(t, err.Error(), "timed out after 3s waiting for restart to complete; the last check failed: ")
		assert.Contains(t, last, "restarting: failed in timeout")
		assert.Equal(t, 1, exitCode(err))
	})
}

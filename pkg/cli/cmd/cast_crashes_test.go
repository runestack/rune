package cmd

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// crashServer lists the instances it holds, by the state in its store.
type crashServer struct {
	generated.UnimplementedInstanceServiceServer
	generated.UnimplementedLogServiceServer
	mu        sync.Mutex
	starting  []*generated.Instance
	failed    []*generated.Instance
	output    map[string]string
	listError error
	calls     int
}

func (s *crashServer) ListInstances(_ context.Context, req *generated.ListInstancesRequest) (*generated.ListInstancesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.listError != nil {
		return nil, s.listError
	}
	var out []*generated.Instance
	switch req.Status {
	case generated.InstanceStatus_INSTANCE_STATUS_STARTING:
		out = s.starting
	case generated.InstanceStatus_INSTANCE_STATUS_FAILED:
		out = s.failed
	default:
		return nil, errors.New("listing without a state measures what runs")
	}
	return &generated.ListInstancesResponse{Instances: out}, nil
}

func (s *crashServer) GetLogs(req *generated.LogRequest, stream generated.LogService_GetLogsServer) error {
	s.mu.Lock()
	output := s.output[strings.TrimPrefix(req.ResourceTarget, "instance/")]
	s.mu.Unlock()
	for _, line := range strings.Split(output, "\n") {
		if err := stream.Send(&generated.LogResponse{Content: line}); err != nil {
			return err
		}
	}
	return nil
}

func (s *crashServer) set(change func()) {
	s.mu.Lock()
	change()
	s.mu.Unlock()
	time.Sleep(6 * crashPollInterval)
}

func crashed(id string) *generated.Instance {
	return &generated.Instance{Id: id, Name: "web-" + id, Namespace: "prod", Status: generated.InstanceStatus_INSTANCE_STATUS_FAILED}
}

// watch runs during while the watcher looks at service web, and returns what
// it showed.
func watch(t *testing.T, s *crashServer, result error, during func()) string {
	t.Helper()
	old := crashPollInterval
	crashPollInterval = 40 * time.Millisecond
	t.Cleanup(func() { crashPollInterval = old })
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterInstanceServiceServer(srv, s)
	generated.RegisterLogServiceServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	api, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5 * time.Second, CallTimeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = api.Close() })

	var out strings.Builder
	err = watchCrashes(api, map[string]*types.Service{
		"web": {Name: "web", Namespace: "prod", Scale: 1}, "off": {Name: "off", Namespace: "prod"},
	}, func(print func(io.Writer)) { print(&out) }, func() error { during(); return result })
	require.Equal(t, result, err)
	return stripANSI(out.String())
}

func TestWatchCrashes_ShowsEachFailureOnce(t *testing.T) {
	failedCast := errors.New("timed out")
	old, oldStart := crashed("old"), crashed("oldstart")
	oldStart.FailureReason, oldStart.StatusMessage, oldStart.UpdatedAt = "RunnerStartError", "no such file", "1"
	s := &crashServer{failed: []*generated.Instance{old, oldStart}, output: map[string]string{
		"old": "not from this cast",
		"a":   "12:01 starting\n12:01 \x1b[31mPermission denied\x1b[0m\x07",
		"b":   "12:09 Permission denied\n12:09 starting",
		"c":   "another reason",
	}}
	out := watch(t, s, failedCast, func() {
		s.set(func() { s.starting = []*generated.Instance{crashed("a")} })
		s.set(func() { s.starting = []*generated.Instance{crashed("b")} })
		s.set(func() { s.starting = []*generated.Instance{crashed("c")} })
	})
	assert.Equal(t, `  ✗ web: instance web-a crashed. Its last output:
      12:01 starting
      12:01 Permission denied
  ✗ web: instance web-c crashed. Its last output:
      another reason
  web failed 3 times during this cast. For more: rune logs c -n prod
`, out)

	// The same record is tried again, so only a change tells a new failure.
	again := crashed("oldstart")
	again.FailureReason, again.StatusMessage, again.UpdatedAt = "RunnerStartError", "no such file", "2"
	out = watch(t, s, nil, func() { s.set(func() { s.failed = []*generated.Instance{again} }) })
	assert.Equal(t, "  ✗ web: instance web-oldstart can't start: no such file\n", out)
}

func TestWatchCrashes_Limits(t *testing.T) {
	s := &crashServer{output: map[string]string{}}
	out := watch(t, s, nil, func() {
		for i := range crashReports + 1 {
			id := string(rune('a' + i))
			s.set(func() {
				s.output[id] = strings.Repeat("line\n", crashLogLines) + "reason " + id + strings.Repeat("x", 2*crashLineLength)
				s.starting = []*generated.Instance{crashed(id)}
			})
		}
	})
	assert.Equal(t, crashReports, strings.Count(out, "crashed"))
	assert.Equal(t, crashReports*(crashLogLines-1), strings.Count(out, "line\n"))
	assert.Equal(t, crashReports, strings.Count(out, "x…\n"))
}

func TestWatchCrashes_WaitsForTheReason(t *testing.T) {
	stopped := crashed("stopped")
	stopped.Status = generated.InstanceStatus_INSTANCE_STATUS_STOPPED
	probe := crashed("probe")
	probe.FailureReason, probe.StatusMessage, probe.FailedAt = "health-check-failure", "Preserved for postmortem", "now"
	up := crashed("up")
	up.Status = generated.InstanceStatus_INSTANCE_STATUS_STARTING

	s := &crashServer{output: map[string]string{"probe": "listening", "up": "fine"}}
	out := watch(t, s, nil, func() {
		s.set(func() { s.starting = []*generated.Instance{stopped, up} })
		s.set(func() { s.output["stopped"] = "all done" })
		s.set(func() { s.starting, s.failed = nil, []*generated.Instance{probe} })
		s.set(func() { s.starting, s.failed = []*generated.Instance{crashed("quiet")}, nil })
	})
	assert.Equal(t, `  ✗ web: instance web-stopped exited. Its last output:
      all done
  ✗ web: instance web-probe failed (health-check-failure). Its last output:
      listening
  ✗ web: instance web-quiet crashed without any output
`, out)

	// The cast may end before the second look.
	out = watch(t, &crashServer{}, nil, func() {})
	assert.Empty(t, out)
	s = &crashServer{}
	out = watch(t, s, errors.New("failed"), func() { s.mu.Lock(); s.starting = []*generated.Instance{crashed("fast")}; s.mu.Unlock() })
	assert.Contains(t, out, "web-fast crashed without any output")
}

func TestWatchCrashes_StopsWithoutPermission(t *testing.T) {
	s := &crashServer{listError: status.Error(codes.PermissionDenied, "no")}
	out := watch(t, s, errors.New("failed"), func() { s.set(func() {}) })
	assert.Empty(t, out)
	assert.Equal(t, 1, s.calls)
}

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"google.golang.org/protobuf/proto"
)

// crashServer has the services and events of a server.
type crashServer struct {
	generated.EventServiceClient
	generated.ServiceServiceClient
	mu       sync.Mutex
	services map[string]*generated.ServiceMetadata // by namespace/name
	log      []*generated.Event
	pageSize int
	tooOld   bool
	denied   bool
	broken   bool // events can't be read
	noGet    bool // a service can't be read
	frozen   bool // it doesn't answer
	noList   bool // nor does it list services
	calls    map[string]int
}

func newCrashServer() *crashServer {
	return &crashServer{services: map[string]*generated.ServiceMetadata{}, calls: map[string]int{}, pageSize: 1000}
}

// answers is false once a caller gave up on a frozen server.
func (s *crashServer) answers(ctx context.Context, not *bool) bool {
	for ctx.Err() == nil {
		s.mu.Lock()
		frozen := *not
		s.mu.Unlock()
		if !frozen {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

func (s *crashServer) set(what *bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*what = true
}

func (s *crashServer) ListEvents(ctx context.Context, req *generated.ListEventsRequest, _ ...grpc.CallOption) (*generated.ListEventsResponse, error) {
	if !s.answers(ctx, &s.frozen) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls["events"]++
	if s.broken {
		return nil, status.Error(codes.Internal, "read stored events: broken")
	}
	if s.denied {
		return nil, status.Error(codes.PermissionDenied, "no")
	}
	resp := &generated.ListEventsResponse{}
	if s.tooOld {
		return resp, nil
	}
	last := int64(len(s.log))
	if req.AfterSeq != nil {
		last = min(last, req.GetAfterSeq()+int64(s.pageSize))
		for _, ev := range s.log[req.GetAfterSeq():last] {
			if ev.Namespace == req.Namespace {
				resp.Events = append(resp.Events, ev)
			}
		}
	}
	resp.LastSeq = &last
	return resp, nil
}

func (s *crashServer) ListServices(ctx context.Context, req *generated.ListServicesRequest, _ ...grpc.CallOption) (*generated.ListServicesResponse, error) {
	if !s.answers(ctx, &s.noList) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls["services"]++
	resp := &generated.ListServicesResponse{}
	for key, meta := range s.services {
		if ns, name, _ := strings.Cut(key, "/"); ns == req.Namespace {
			resp.Services = append(resp.Services, &generated.Service{Namespace: ns, Name: name, Metadata: meta})
		}
	}
	return resp, nil
}

func (s *crashServer) GetService(_ context.Context, req *generated.GetServiceRequest, _ ...grpc.CallOption) (*generated.ServiceResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls["service"]++
	if s.noGet {
		return nil, status.Error(codes.Internal, "broken")
	}
	meta := s.services[req.Namespace+"/"+req.Name]
	if meta == nil {
		return nil, status.Error(codes.NotFound, "no such service")
	}
	return &generated.ServiceResponse{Service: &generated.Service{Namespace: req.Namespace, Name: req.Name, Metadata: meta}}, nil
}

func (s *crashServer) called(what string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[what]
}

func (s *crashServer) store(key string, template int64, updatedAt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.services[key] = &generated.ServiceMetadata{TemplateGeneration: template, UpdatedAt: updatedAt}
}

// emit adds events, and waits until the watcher has seen them.
func (s *crashServer) emit(evs ...*generated.Event) {
	s.mu.Lock()
	s.log = append(s.log, evs...)
	s.mu.Unlock()
	time.Sleep(6 * crashPollInterval)
}

func failure(instance, reason, message string, template int64) *generated.Event {
	service, _, _ := strings.Cut(instance, "-")
	return &generated.Event{Kind: "Instance", Namespace: "prod", Name: instance, Uid: "id-" + instance, Service: service,
		Level: "ERR", Reason: reason, Message: message, TemplateGeneration: template, LastSeen: "2026-01-01T10:00:00Z"}
}

func crash(instance string, code int32, template int64) *generated.Event {
	ev := failure(instance, "InstanceCrashed", fmt.Sprintf("its container exited with code %d", code), template)
	ev.ExitCode = proto.Int32(code)
	return ev
}

// watch runs during while the watcher looks at the services, which are
// namespace/name, and returns what it showed.
func watch(t *testing.T, s *crashServer, result error, during func(), services ...string) string {
	t.Helper()
	old := crashPollInterval
	crashPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { crashPollInterval = old })
	cast := map[string]*types.Service{"off": {Name: "off", Namespace: "prod"}}
	for _, key := range services {
		ns, name, _ := strings.Cut(key, "/")
		cast[key] = &types.Service{Name: name, Namespace: ns, Scale: 1}
	}
	var out strings.Builder
	w := &crashWatcher{events: s, services: s, show: func(print func(io.Writer)) { print(&out) }}
	err := w.watch(cast, func() error { during(); return result })
	require.Equal(t, result, err)
	return stripANSI(out.String())
}

var errVerify = errors.New("release verify timed out")

func TestWatchCrashes_ShowsEachFailureOnce(t *testing.T) {
	s := newCrashServer()
	s.log = []*generated.Event{crash("web-old", 9, 1)}
	info, down := failure("web-info", "", "Instance running", 1), failure("web-down", "InstanceStoppedWhileDown", "stopped", 1)
	info.Level, down.Level = "INFO", "WARN"
	lost := failure("web-d", "InstanceLost", "its container no longer exists", 1)
	lost.Level = "WARN"
	service := failure("web", "UpdateStalled", "no progress", 1)
	service.Kind = "Service"
	volume := &generated.Event{Kind: "Volume", Namespace: "prod", Name: "data", Level: "ERR", Reason: "ProvisionFailed", Message: "no space"}
	out := watch(t, s, errVerify, func() {
		s.emit(crash("web-a", 1, 1), info, down, service, volume, crash("other-a", 1, 1), crash("off-a", 1, 1))
		s.emit(crash("web-b", 1, 1))
		s.emit(crash("web-c", 137, 1), lost)
	}, "prod/web")
	assert.Equal(t, `  ✗ web-a: its container exited with code 1
  ✗ web-c: its container exited with code 137
  ✗ web-d: its container no longer exists
  4 instances of web failed during this cast. For the output of web-c: rune logs id-web-c -n prod
`, out)

	// No summary when it came up after all.
	out = watch(t, s, nil, func() { s.emit(failure("web-e", "HealthCheckFailed", "its health check failed", 1)) }, "prod/web")
	assert.Equal(t, "  ✗ web-e: its health check failed\n", out)
}

func TestWatchCrashes_FailureRightBeforeTheEnd(t *testing.T) {
	s := newCrashServer()
	at := func(ev *generated.Event) func() {
		return func() { s.mu.Lock(); s.log = append(s.log, ev); s.mu.Unlock() }
	}
	out := watch(t, s, errVerify, at(crash("web-a", 1, 1)), "prod/web")
	assert.Equal(t, "  ✗ web-a: its container exited with code 1\n  For the output of web-a: rune logs id-web-a -n prod\n", out)

	// The error can say it already.
	verify := errors.New("release verify: service service/prod/web entered Failed during release verify: no such image")
	out = watch(t, s, verify, at(failure("web-b", "RunnerCreateError", "no such image", 1)), "prod/web")
	assert.Empty(t, out)

	// It says so for one service only.
	out = watch(t, s, verify, at(failure("we-b", "RunnerCreateError", "no such image", 1)), "prod/web", "prod/we")
	assert.Equal(t, "  ✗ we-b can't start: no such image\n", out)
}

func TestWatchCrashes_OnlyTheVersionBeingCast(t *testing.T) {
	const before, applied = "2026-01-01T09:00:00Z", "2026-01-01T10:00:00Z"
	retried := func(message string) *generated.Event {
		ev := failure("web-stuck", "RunnerCreateError", message, 3)
		ev.LastSeen = "2026-01-01T10:00:30Z"
		return ev
	}
	for name, tc := range map[string]struct {
		template int64 // after the cast
		want     string
	}{
		"template changed": {5, "  ✗ web-stuck can't start: no such image as well\n  ✗ web-new: its container exited with code 3\n"},
		"same template":    {3, "  ✗ web-old: its container exited with code 2\n  ✗ web-stuck can't start: no such image\n  ✗ web-stuck can't start: no such image as well\n"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newCrashServer()
			s.store("prod/web", 3, before)
			out := watch(t, s, nil, func() {
				s.emit(crash("web-older", 1, 2), crash("web-old", 2, 3), failure("web-stuck", "RunnerCreateError", "no such image", 3))
				s.store("prod/web", tc.template, applied)
				s.emit()
				s.emit(retried("no such image as well"))
				if tc.template == 5 {
					late := crash("web-old2", 2, 3)
					late.LastSeen = "2026-01-01T10:00:30Z"
					s.emit(late, crash("web-new", 3, 5))
				}
				asked := s.called("service")
				s.emit()
				assert.Equal(t, asked, s.called("service"), "nothing is left to decide")
			}, "prod/web")
			assert.Equal(t, tc.want, out)
		})
	}

	// The cast failed before it got to this service.
	s := newCrashServer()
	s.store("prod/web", 3, before)
	assert.Empty(t, watch(t, s, errVerify, func() { s.emit(crash("web-old", 2, 3)) }, "prod/web"))
}

func TestWatchCrashes_Limits(t *testing.T) {
	s := newCrashServer()
	out := watch(t, s, nil, func() {
		for i := range crashReports + 1 {
			s.emit(failure(fmt.Sprintf("web-%d", i), "RunnerStartError",
				"\x1b[31mreason\x07 "+strings.Repeat("abcd"[i:i+1], 2*crashLineLength), 1))
		}
	}, "prod/web")
	assert.Equal(t, crashReports, strings.Count(out, "can't start: reason "))
	assert.Equal(t, crashReports, strings.Count(out, "…\n"))
	assert.NotContains(t, out, "\x07")

	// IDs and times in an error don't make it another one.
	s = newCrashServer()
	out = watch(t, s, nil, func() {
		s.emit(failure("web-a", "RunnerStartError", "container 1a2b at 10:01: no such file", 1),
			failure("web-a", "RunnerStartError", "container c4d at 10:02: no such file", 1))
	}, "prod/web")
	assert.Equal(t, 1, strings.Count(out, "\n"), out)
}

func TestWatchCrashes_ManyServices(t *testing.T) {
	s := newCrashServer()
	s.pageSize = 7
	var services []string
	var evs []*generated.Event
	for i := range 60 {
		services = append(services, fmt.Sprintf("prod/s%d", i))
		s.store(services[i], 1, "2026-01-01T09:00:00Z")
		evs = append(evs, crash(fmt.Sprintf("s%d-0", i), 1, 2))
	}
	out := watch(t, s, nil, func() { s.emit(evs...) }, services...)
	assert.Equal(t, 60, strings.Count(out, "✗"))
	assert.Equal(t, 1, s.calls["services"])
	assert.Zero(t, s.calls["service"])
	assert.Less(t, s.calls["events"], 40)
}

func TestWatchCrashes_NamesTheNamespaceIfThereAreSeveral(t *testing.T) {
	s := newCrashServer()
	out := watch(t, s, errVerify, func() { s.emit(crash("web-a", 1, 1), crash("web-b", 1, 1)) }, "prod/web", "test/web")
	assert.Equal(t, "  ✗ prod/web-a: its container exited with code 1\n"+
		"  2 instances of prod/web failed during this cast. For the output of prod/web-b: rune logs id-web-b -n prod\n", out)
}

func TestWatchCrashes_SaysWhyItCannot(t *testing.T) {
	for want, change := range map[string]func(*crashServer){
		"no permission to read events":   func(s *crashServer) { s.denied = true },
		"the server is too old for that": func(s *crashServer) { s.tooOld = true },
	} {
		s := newCrashServer()
		change(s)
		out := watch(t, s, errVerify, func() { s.emit(crash("web-a", 1, 1)) }, "prod/web")
		want = "  Can't show why services in prod don't come up: " + want + "\n"
		assert.Equal(t, want, out)
		assert.Equal(t, 1, s.calls["events"], "it asks only once")
		assert.Equal(t, want, watch(t, s, fmt.Errorf("%w after 1s", client.ErrCastTimeout), func() {}, "prod/web"))

		assert.Empty(t, watch(t, s, errors.New("the plan has changed"), func() {}, "prod/web"), "a cast that didn't wait")
		assert.Empty(t, watch(t, s, nil, func() {}, "prod/web"))
	}
}

// dev.154 numbers its events, but doesn't say which service they are about.
func TestWatchCrashes_ServerThatDoesNotNameTheService(t *testing.T) {
	s := newCrashServer()
	ready := failure("web-a", "Ready", "readiness probe passed", 0)
	ready.Level, ready.Service = "INFO", ""
	out := watch(t, s, errVerify, func() { s.emit(ready) }, "prod/web")
	assert.Equal(t, "  Can't show why services in prod don't come up: the server is too old for that\n", out)
}

func TestWatchCrashes_ReadingFailsLater(t *testing.T) {
	s := newCrashServer()
	out := watch(t, s, errVerify, func() {
		s.emit(crash("web-a", 1, 1))
		s.set(&s.broken)
		s.emit(crash("web-b", 2, 1))
	}, "prod/web")
	assert.Equal(t, `  ✗ web-a: its container exited with code 1
  For the output of web-a: rune logs id-web-a -n prod
  Can't show why services in prod don't come up: can't read events: read stored events: broken
`, out)

	s = newCrashServer()
	s.store("prod/web", 3, "2026-01-01T09:00:00Z")
	s.set(&s.noGet)
	out = watch(t, s, errVerify, func() { s.emit(crash("web-a", 1, 3)) }, "prod/web")
	assert.Equal(t, "  Can't show why services in prod don't come up: can't read the service: broken\n", out)

	// It works again before the end.
	s = newCrashServer()
	out = watch(t, s, errVerify, func() {
		s.set(&s.broken)
		s.emit(crash("web-a", 1, 1))
		s.mu.Lock()
		s.broken = false
		s.mu.Unlock()
		s.emit()
	}, "prod/web")
	assert.NotContains(t, out, "Can't show")
	assert.Contains(t, out, "✗ web-a")
}

func TestWatchCrashes_DoesNotWaitLongForTheServer(t *testing.T) {
	s := newCrashServer()
	s.set(&s.frozen)
	start := time.Now()
	var began time.Duration
	out := watch(t, s, errVerify, func() { began = time.Since(start) }, "prod/web", "test/web")
	assert.Less(t, began, crashTimeBefore+time.Second)
	assert.Less(t, time.Since(start), crashTimeBefore+crashTimeAfter+time.Second)
	assert.Equal(t, 2, strings.Count(out, "the server doesn't answer"), out)

	// A slow start doesn't lose what comes later.
	s = newCrashServer()
	s.set(&s.frozen)
	out = watch(t, s, nil, func() {
		s.mu.Lock()
		s.frozen = false
		s.mu.Unlock()
		s.emit()
		s.emit(crash("web-a", 1, 1))
	}, "prod/web")
	assert.Equal(t, "  ✗ web-a: its container exited with code 1\n", out)

	// Nothing is shown before it knows which version there was.
	s = newCrashServer()
	s.store("prod/web", 3, "2026-01-01T09:00:00Z")
	s.set(&s.noList)
	assert.Empty(t, watch(t, s, nil, func() { s.emit(crash("web-old", 1, 3)) }, "prod/web"))
}

func TestCastError_IsSafeToPrint(t *testing.T) {
	cause := fmt.Errorf("%w: \x1b[31mred\x1b[0m\x1b]0;title\x07 %s\nsecond line", client.ErrCastTimeout, strings.Repeat("x", 2*crashLineLength))
	err := castError{cause}
	assert.ErrorIs(t, err, client.ErrCastTimeout)
	assert.NotContains(t, err.Error(), "\x1b")
	assert.NotContains(t, err.Error(), "\x07")
	assert.Contains(t, err.Error(), "red")
	assert.True(t, strings.HasSuffix(err.Error(), "x\nsecond line"), "not cut")
}

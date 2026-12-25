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
	// noFailures is why it doesn't list only the failures, OK if it does.
	noFailures codes.Code
	// afterwards is how long a call goes on after its caller gave up.
	afterwards time.Duration
	calls      map[string]int
}

func newCrashServer() *crashServer {
	return &crashServer{services: map[string]*generated.ServiceMetadata{}, calls: map[string]int{}, pageSize: 1000}
}

// answers is false once a caller gave up on a frozen server.
func (s *crashServer) answers(ctx context.Context) bool {
	for ctx.Err() == nil {
		s.mu.Lock()
		frozen := s.frozen
		s.mu.Unlock()
		if !frozen {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(s.afterwards)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls["finished"]++
	return false
}

func (s *crashServer) set(what *bool, to bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*what = to
}

// readable returns an error if events can't be read. The caller holds s.mu.
func (s *crashServer) readable() error {
	s.calls["events"]++
	if s.broken {
		return status.Error(codes.Internal, "read stored events: broken")
	}
	if s.denied {
		return status.Error(codes.PermissionDenied, "no")
	}
	return nil
}

func (s *crashServer) ListInstanceFailures(ctx context.Context, req *generated.ListInstanceFailuresRequest, _ ...grpc.CallOption) (*generated.ListInstanceFailuresResponse, error) {
	if s.noFailures != codes.OK {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls["no failures"]++
		return nil, status.Error(s.noFailures, "no")
	}
	if !s.answers(ctx) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.readable(); err != nil {
		return nil, err
	}
	resp := &generated.ListInstanceFailuresResponse{LastSeq: req.GetAfterSeq()}
	for i, ev := range s.log {
		e := types.Event{Kind: ev.Kind, Level: types.EventLevel(ev.Level), Reason: ev.Reason}
		if ev.Namespace != req.Namespace || !e.IsInstanceFailure() || int64(i) < req.GetAfterSeq() {
			continue
		}
		if req.AfterSeq == nil {
			resp.LastSeq = int64(i) + 1 // the last one, as Limit is 1
			continue
		}
		if len(resp.Events) == s.pageSize {
			break
		}
		resp.Events, resp.LastSeq = append(resp.Events, ev), int64(i)+1
	}
	return resp, nil
}

func (s *crashServer) ListEvents(ctx context.Context, req *generated.ListEventsRequest, _ ...grpc.CallOption) (*generated.ListEventsResponse, error) {
	if !s.answers(ctx) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls["all events"]++
	if err := s.readable(); err != nil {
		return nil, err
	}
	resp := &generated.ListEventsResponse{}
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

// plan replaces the services that there are now.
func (s *crashServer) plan(services map[string]*types.Service) *client.Plan {
	s.mu.Lock()
	defer s.mu.Unlock()
	plan := &client.Plan{}
	for _, svc := range services {
		ch := client.PlannedChange{ResourceType: "service", Namespace: svc.Namespace, Name: svc.Name}
		if !s.tooOld {
			ch.Replaces = &client.ServiceVersion{}
		}
		if meta := s.services[svc.Namespace+"/"+svc.Name]; meta != nil && !s.tooOld {
			ch.Replaces = &client.ServiceVersion{TemplateGeneration: meta.TemplateGeneration, UpdatedAt: meta.UpdatedAt}
		}
		plan.Changes = append(plan.Changes, ch)
	}
	return plan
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
	err := w.watch(s.plan(cast), cast, func() error { during(); return result })
	require.Equal(t, result, err)
	return stripANSI(out.String())
}

var errVerify = errors.New("release verify timed out")

func TestWatchCrashes_ShowsEachFailureOnce(t *testing.T) {
	for _, noFailures := range []codes.Code{codes.OK, codes.Unimplemented, codes.PermissionDenied} {
		t.Run(noFailures.String(), func(t *testing.T) { showsEachFailureOnce(t, noFailures) })
	}
}

func showsEachFailureOnce(t *testing.T, noFailures codes.Code) {
	s := newCrashServer()
	s.noFailures = noFailures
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
	assert.Equal(t, noFailures != codes.OK, s.called("all events") > 0)
	assert.LessOrEqual(t, s.called("no failures"), 2, "once per cast")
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

	// Both versions were written in the same second.
	s := newCrashServer()
	s.store("prod/web", 3, before)
	assert.Contains(t, watch(t, s, nil, func() {
		s.store("prod/web", 5, before)
		s.emit(retried("no such image"))
	}, "prod/web"), "no such image")

	// The cast failed before it got to this service.
	s = newCrashServer()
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
	const denied, tooOld = "no permission to read events", "the server is too old for that"
	for _, tc := range []struct {
		why    string
		change func(*crashServer)
	}{
		{denied, func(s *crashServer) { s.denied = true }},
		{denied, func(s *crashServer) { s.denied, s.noFailures = true, codes.Unimplemented }},
		{tooOld, func(s *crashServer) { s.tooOld = true }},
	} {
		s := newCrashServer()
		tc.change(s)
		out := watch(t, s, errVerify, func() { s.emit(crash("web-a", 1, 1)) }, "prod/web")
		want := "  Can't show why services in prod don't come up: " + tc.why + "\n"
		assert.Equal(t, want, out)
		assert.LessOrEqual(t, s.calls["events"], 2, "it asks each call once")
		assert.Equal(t, want, watch(t, s, fmt.Errorf("%w after 1s", client.ErrCastTimeout), func() {}, "prod/web"))

		assert.Empty(t, watch(t, s, errors.New("the plan has changed"), func() {}, "prod/web"), "a cast that didn't wait")
		assert.Empty(t, watch(t, s, nil, func() {}, "prod/web"))
	}
}

func TestWatchCrashes_ReadingFailsLater(t *testing.T) {
	s := newCrashServer()
	out := watch(t, s, errVerify, func() {
		s.emit(crash("web-a", 1, 1))
		s.set(&s.broken, true)
		s.emit(crash("web-b", 2, 1))
	}, "prod/web")
	assert.Equal(t, `  ✗ web-a: its container exited with code 1
  For the output of web-a: rune logs id-web-a -n prod
  More may have failed in prod: can't read events: read stored events: broken
`, out)

	s = newCrashServer()
	s.store("prod/web", 3, "2026-01-01T09:00:00Z")
	s.set(&s.noGet, true)
	out = watch(t, s, errVerify, func() { s.emit(crash("web-a", 1, 3)) }, "prod/web")
	assert.Equal(t, "  Can't show why services in prod don't come up: can't read the service: broken\n", out)

	// It works again before the end.
	s = newCrashServer()
	out = watch(t, s, errVerify, func() {
		s.set(&s.broken, true)
		s.emit(crash("web-a", 1, 1))
		s.set(&s.broken, false)
		s.emit()
	}, "prod/web")
	assert.NotContains(t, out, "can't read")
	assert.Contains(t, out, "✗ web-a")
}

func TestWatchCrashes_DoesNotWaitLongForTheServer(t *testing.T) {
	s := newCrashServer()
	s.set(&s.frozen, true)
	start := time.Now()
	var began time.Duration
	out := watch(t, s, errVerify, func() { began = time.Since(start) }, "prod/web", "test/web")
	assert.InDelta(t, 2, began.Seconds(), 0.5)
	assert.InDelta(t, 2, time.Since(start).Seconds(), 0.5, "there is nothing more to read")
	assert.Equal(t, 2, strings.Count(out, "the server took too long to answer"), out)

	// It freezes during the cast.
	s = newCrashServer()
	var ended time.Time
	out = watch(t, s, errVerify, func() { s.set(&s.frozen, true); ended = time.Now() }, "prod/web")
	assert.InDelta(t, 3, time.Since(ended).Seconds(), 0.5)
	assert.Contains(t, out, "can't read events")
}

// By the time such a server says where its events end, the cast may have crashed
// something.
func TestWatchCrashes_ServerAnswersTooLate(t *testing.T) {
	s := newCrashServer()
	s.store("prod/web", 3, "2026-01-01T09:00:00Z")
	s.set(&s.frozen, true)
	out := watch(t, s, errVerify, func() {
		s.store("prod/web", 4, "2026-01-01T10:00:00Z")
		s.emit(crash("web-a", 1, 4))
		s.set(&s.frozen, false)
		s.emit(crash("web-b", 1, 4))
	}, "prod/web")
	assert.Equal(t, "  Can't show why services in prod don't come up: the server took too long to answer\n", out)
}

// The first call can be renewing the login, and its new token must be saved.
func TestWatchCrashes_LetsTheFirstCallFinish(t *testing.T) {
	s := newCrashServer()
	s.set(&s.frozen, true)
	s.afterwards = 300 * time.Millisecond
	watch(t, s, nil, func() {}, "prod/web")
	assert.Equal(t, 1, s.called("finished"))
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

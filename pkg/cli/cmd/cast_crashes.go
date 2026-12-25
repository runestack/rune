package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// crashExtraTime is how much longer a cast may take, before and after.
	crashExtraTime  = 10 * time.Second
	crashEventLimit = 1000
	crashLineLength = 300
	// crashReports is how many different failures are shown per service.
	crashReports = 3
)

// crashPollInterval is lowered by tests.
var crashPollInterval = time.Second

// crashWatcher shows why a service doesn't come up while a cast waits for it.
// The server only says so once it gives up, if at all.
type crashWatcher struct {
	events     generated.EventServiceClient
	services   generated.ServiceServiceClient
	namespaces []*watchedNamespace
	show       func(print func(io.Writer))
	err        error // how the cast ended
}

type watchedNamespace struct {
	name     string
	services map[string]*watchedService
	last     int64  // number of the last event read
	blind    string // why its events can't be read, if so
}

type watchedService struct {
	namespace, name string
	// before is the service as the cast found it, nil if there was none.
	before *generated.ServiceMetadata
	// held are failures of instances that aren't newer than before. Whether they
	// are about the version being cast shows once the cast has written the
	// service: not every cast changes what its instances are made from.
	held     []*generated.Event
	shown    map[string]bool // by failureKey
	failed   map[string]bool // by instance ID
	withLogs *generated.Event
}

// watchCrashes runs apply, and shows why instances of services fail in the
// meantime.
func watchCrashes(api *client.Client, services map[string]*types.Service, show func(func(io.Writer)), apply func() error) error {
	w := &crashWatcher{
		events:   generated.NewEventServiceClient(api.Conn()),
		services: generated.NewServiceServiceClient(api.Conn()),
		show:     show,
	}
	return w.watch(services, apply)
}

func (w *crashWatcher) watch(services map[string]*types.Service, apply func() error) error {
	before, cancelBefore := context.WithTimeout(context.Background(), crashExtraTime)
	defer cancelBefore()
	w.begin(before, services)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(crashPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.poll(ctx)
			}
		}
	}()
	err := apply()
	cancel()
	<-done
	if err != nil {
		// A failure can end the cast before it was seen.
		after, cancelAfter := context.WithTimeout(context.Background(), crashExtraTime)
		defer cancelAfter()
		w.err = err
		w.poll(after)
		w.summarize()
	}
	return err
}

// begin notes where the events of each namespace end now, and which version of
// each service there is.
func (w *crashWatcher) begin(ctx context.Context, services map[string]*types.Service) {
	byName := map[string]*watchedNamespace{}
	for _, svc := range services {
		if svc.Scale == 0 {
			continue
		}
		ns := byName[svc.Namespace]
		if ns == nil {
			ns = &watchedNamespace{name: svc.Namespace, services: map[string]*watchedService{}}
			byName[svc.Namespace] = ns
		}
		ns.services[svc.Name] = &watchedService{namespace: svc.Namespace, name: svc.Name,
			shown: map[string]bool{}, failed: map[string]bool{}}
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		ns := byName[name]
		w.namespaces = append(w.namespaces, ns)
		ns.blind = w.beginNamespace(ctx, ns)
	}
}

func (w *crashWatcher) beginNamespace(ctx context.Context, ns *watchedNamespace) (blind string) {
	resp, err := w.events.ListEvents(ctx, &generated.ListEventsRequest{Namespace: ns.name, Limit: 1})
	switch {
	case status.Code(err) == codes.PermissionDenied:
		return "no permission to read events"
	case err != nil:
		return "can't read events: " + printable(status.Convert(err).Message())
	case resp.LastSeq == nil:
		return "the server is too old to follow its events"
	}
	ns.last = resp.GetLastSeq()

	stored, err := w.services.ListServices(ctx, &generated.ListServicesRequest{Namespace: ns.name})
	if err != nil {
		return "can't list services: " + printable(status.Convert(err).Message())
	}
	for _, svc := range stored.Services {
		if s := ns.services[svc.Name]; s != nil {
			s.before = svc.Metadata
		}
	}
	return ""
}

// poll shows what failed since the last time.
func (w *crashWatcher) poll(ctx context.Context) {
	for _, ns := range w.namespaces {
		if ns.blind != "" {
			continue
		}
		for w.read(ctx, ns) {
		}
		for _, name := range slices.Sorted(maps.Keys(ns.services)) {
			w.settle(ctx, ns.services[name])
		}
	}
}

// read takes the next events of the namespace, and reports whether there may be
// more.
func (w *crashWatcher) read(ctx context.Context, ns *watchedNamespace) bool {
	resp, err := w.events.ListEvents(ctx, &generated.ListEventsRequest{
		Namespace: ns.name, AfterSeq: &ns.last, Limit: crashEventLimit})
	if err != nil || resp.LastSeq == nil {
		return false // the next poll tries again
	}
	for _, ev := range resp.Events {
		s := ns.services[ev.Service]
		switch {
		case s == nil || !isFailure(ev):
		case s.before == nil || ev.TemplateGeneration > s.before.TemplateGeneration:
			w.report(s, ev)
		default:
			s.held = append(s.held, ev)
		}
	}
	more := resp.GetLastSeq() != ns.last
	ns.last = resp.GetLastSeq()
	return more
}

// settle shows those of the held failures that are about the version being cast,
// and forgets the rest, once the cast has written the service.
func (w *crashWatcher) settle(ctx context.Context, s *watchedService) {
	if len(s.held) == 0 {
		return
	}
	resp, err := w.services.GetService(ctx, &generated.GetServiceRequest{Namespace: s.namespace, Name: s.name})
	if err != nil || resp.GetService().GetMetadata().GetUpdatedAt() == s.before.GetUpdatedAt() {
		return
	}
	now := resp.Service.Metadata
	for _, ev := range s.held {
		// An instance that couldn't start is tried again from the service as it is
		// then, but keeps the number of the version it was first made from.
		retried := couldNotStart(ev) && later(ev.LastSeen, now.UpdatedAt)
		if ev.TemplateGeneration == now.TemplateGeneration || retried {
			w.report(s, ev)
		}
	}
	s.held = nil
}

func later(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	return errA == nil && errB == nil && ta.After(tb)
}

func (w *crashWatcher) report(s *watchedService, ev *generated.Event) {
	s.failed[ev.Uid] = true
	what := ": "
	switch {
	case couldNotStart(ev):
		what = " can't start: "
	case ev.Reason != reasonLost:
		s.withLogs = ev
	}
	key := failureKey(ev)
	if s.shown[key] || len(s.shown) >= crashReports {
		return
	}
	s.shown[key] = true
	if w.err != nil && strings.Contains(w.err.Error(), ev.Message) {
		return // it's shown with the error
	}
	w.show(func(out io.Writer) {
		fmt.Fprintf(out, "  %s %s%s%s\n", format.Error("✗"), w.name(s, ev.Name), what, printable(ev.Message))
	})
}

// name says which namespace it is in, if the cast has several.
func (w *crashWatcher) name(s *watchedService, name string) string {
	if len(w.namespaces) > 1 {
		return s.namespace + "/" + name
	}
	return name
}

// summarize says after a failed cast how much failed, and how to see more.
func (w *crashWatcher) summarize() {
	for _, ns := range w.namespaces {
		if ns.blind != "" {
			// Not for a cast that the server refused.
			if errors.Is(w.err, client.ErrCastTimeout) || strings.Contains(w.err.Error(), "release verify") {
				w.show(func(out io.Writer) {
					fmt.Fprintf(out, "  Can't show why services in %s don't come up: %s\n", ns.name, ns.blind)
				})
			}
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(ns.services)) {
			s := ns.services[name]
			var parts []string
			if n := len(s.failed); n > 1 {
				parts = append(parts, fmt.Sprintf("%d instances of %s failed during this cast.", n, w.name(s, s.name)))
			}
			if s.withLogs != nil {
				parts = append(parts, fmt.Sprintf("For the output of %s: rune logs %s -n %s",
					w.name(s, s.withLogs.Name), s.withLogs.Uid, s.namespace))
			}
			if len(parts) > 0 {
				w.show(func(out io.Writer) { fmt.Fprintf(out, "  %s\n", strings.Join(parts, " ")) })
			}
		}
	}
}

// Reasons of events about an instance that was up before. All other errors of
// instances are about starting one.
const (
	reasonCrashed   = "InstanceCrashed"
	reasonLost      = "InstanceLost"
	reasonUnhealthy = "HealthCheckFailed"
)

func isFailure(ev *generated.Event) bool {
	return ev.Kind == "Instance" && (ev.Level == string(types.EventLevelError) || ev.Reason == reasonLost)
}

func couldNotStart(ev *generated.Event) bool {
	return ev.Reason != reasonCrashed && ev.Reason != reasonLost && ev.Reason != reasonUnhealthy
}

var wordWithDigit = regexp.MustCompile(`\S*\d\S*`)

// failureKey is equal for failures that look the same: a service that keeps
// crashing gets a new instance each time, and errors have IDs and times in them.
func failureKey(ev *generated.Event) string {
	code := "unknown"
	if ev.ExitCode != nil {
		code = fmt.Sprint(ev.GetExitCode())
	}
	return strings.Join([]string{ev.Reason, code, wordWithDigit.ReplaceAllString(ev.Message, "#")}, "\n")
}

// printable makes text from the server safe to show: one line, of a limited
// length, without codes that change the terminal.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n':
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, stripAnsiTable(s))
	s = strings.TrimRight(s, " ")
	if runes := []rune(s); len(runes) > crashLineLength {
		s = string(runes[:crashLineLength]) + "…"
	}
	return s
}

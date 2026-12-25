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
	// How much longer a cast may take, before and after.
	crashTimeBefore = 2 * time.Second
	crashTimeAfter  = 3 * time.Second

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
	// begun is closed once last and blind are set.
	begun  chan struct{}
	last   int64  // number of the last event read
	blind  string // why its events can't be followed, if so
	late   bool   // it hadn't begun when the cast started
	unread string // why the last read failed, if it did
	// allEvents is set if the server has no list of only the failures. Reading
	// all events needs a right that few CI tokens have.
	allEvents bool
}

type watchedService struct {
	ref types.OwnerRef
	// before is the version that the cast found, empty if there was none.
	before client.ServiceVersion
	// held are failures of instances that aren't newer than before. Whether they
	// are about the version being cast shows once the cast has written the
	// service: not every cast changes what its instances are made from.
	held     []*generated.Event
	shown    map[string]bool // by failureKey
	failed   map[string]bool // by instance ID
	withLogs *generated.Event
}

// watchCrashes runs apply, which does what plan says, and shows why instances of
// services fail in the meantime. The error it returns is apply's, safe to print.
func watchCrashes(api *client.Client, plan *client.Plan, services map[string]*types.Service, show func(func(io.Writer)), apply func() error) error {
	w := &crashWatcher{
		events:   generated.NewEventServiceClient(api.Conn()),
		services: generated.NewServiceServiceClient(api.Conn()),
		show:     show,
	}
	if err := w.watch(plan, services, apply); err != nil {
		return castError{err}
	}
	return nil
}

func (w *crashWatcher) watch(plan *client.Plan, services map[string]*types.Service, apply func() error) error {
	beginning, cancelBegin := context.WithCancel(context.Background())
	w.addServices(plan, services)
	w.begin(beginning)
	defer func() {
		cancelBegin()
		// One can be renewing the login, whose new token must still be saved.
		for _, ns := range w.namespaces {
			<-ns.begun
		}
	}()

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
		after, cancelAfter := context.WithTimeout(context.Background(), crashTimeAfter)
		defer cancelAfter()
		w.err = err
		w.poll(after)
		w.summarize()
	}
	return err
}

// addServices notes which services to watch, and the version of each that the
// plan replaces.
func (w *crashWatcher) addServices(plan *client.Plan, services map[string]*types.Service) {
	replaces := map[types.OwnerRef]*client.ServiceVersion{}
	for _, ch := range plan.Changes {
		replaces[types.OwnerRef{ResourceType: types.ResourceType(ch.ResourceType), Namespace: ch.Namespace, Name: ch.Name}] = ch.Replaces
	}
	byName := map[string]*watchedNamespace{}
	for _, svc := range services {
		if svc.Scale == 0 {
			continue
		}
		ns := byName[svc.Namespace]
		if ns == nil {
			ns = &watchedNamespace{name: svc.Namespace, services: map[string]*watchedService{}, begun: make(chan struct{})}
			byName[svc.Namespace] = ns
		}
		s := &watchedService{
			ref:   types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: svc.Namespace, Name: svc.Name},
			shown: map[string]bool{}, failed: map[string]bool{},
		}
		ns.services[svc.Name] = s
		if version := replaces[s.ref]; version != nil {
			s.before = *version
		} else {
			// Such a server doesn't report crashes either.
			ns.blind = "the server is too old for that"
		}
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		w.namespaces = append(w.namespaces, byName[name])
	}
}

// begin finds out where the events of each namespace end now. It returns after
// crashTimeBefore at the latest. What it learns later is no use: the cast may
// have crashed something by then.
func (w *crashWatcher) begin(ctx context.Context) {
	for _, ns := range w.namespaces {
		go func() {
			defer close(ns.begun)
			if ns.blind != "" {
				return
			}
			_, last, err := w.list(ctx, ns, nil, 1)
			if err != nil {
				ns.blind = whyUnread(err)
			}
			ns.last = last
		}()
	}
	limit, cancel := context.WithTimeout(ctx, crashTimeBefore)
	defer cancel()
	for _, ns := range w.namespaces {
		select {
		case <-ns.begun:
		case <-limit.Done():
		}
		select {
		case <-ns.begun:
		default:
			ns.late = true
		}
	}
}

// list returns the newest events of the namespace, or with after those after that
// number, and the number to go on with. Not all are failures if the server has no
// list of only those, or the caller may read events but not list instances.
func (w *crashWatcher) list(ctx context.Context, ns *watchedNamespace, after *int64, limit int32) ([]*generated.Event, int64, error) {
	if !ns.allEvents {
		resp, err := w.events.ListInstanceFailures(ctx, &generated.ListInstanceFailuresRequest{Namespace: ns.name, AfterSeq: after, Limit: limit})
		if code := status.Code(err); code != codes.Unimplemented && code != codes.PermissionDenied {
			return resp.GetEvents(), resp.GetLastSeq(), err
		}
		ns.allEvents = true
	}
	resp, err := w.events.ListEvents(ctx, &generated.ListEventsRequest{Namespace: ns.name, AfterSeq: after, Limit: limit})
	return resp.GetEvents(), resp.GetLastSeq(), err
}

func whyUnread(err error) string {
	if status.Code(err) == codes.PermissionDenied {
		return "no permission to read events"
	}
	return "can't read events: " + printable(status.Convert(err).Message())
}

// poll shows what failed since the last time.
func (w *crashWatcher) poll(ctx context.Context) {
	for _, ns := range w.namespaces {
		if ns.late || ns.blind != "" {
			continue
		}
		for w.read(ctx, ns) {
		}
		for _, name := range slices.Sorted(maps.Keys(ns.services)) {
			if err := w.settle(ctx, ns.services[name]); err != nil {
				ns.unread = "can't read the service: " + printable(status.Convert(err).Message())
			}
		}
	}
}

// read takes the next events of the namespace, and reports whether there may be
// more.
func (w *crashWatcher) read(ctx context.Context, ns *watchedNamespace) bool {
	events, last, err := w.list(ctx, ns, &ns.last, crashEventLimit)
	if err != nil {
		ns.unread = whyUnread(err)
		return false // the next poll tries again
	}
	ns.unread = ""
	for _, ev := range events {
		s := ns.services[ev.Service]
		switch {
		case s == nil || !isFailure(ev):
		case ev.TemplateGeneration > s.before.TemplateGeneration:
			w.report(s, ev)
		default:
			s.held = append(s.held, ev)
		}
	}
	more := last != ns.last
	ns.last = last
	return more
}

// settle shows those of the held failures that are about the version being cast,
// and forgets the rest, once the cast has written the service.
func (w *crashWatcher) settle(ctx context.Context, s *watchedService) error {
	if len(s.held) == 0 {
		return nil
	}
	resp, err := w.services.GetService(ctx, &generated.GetServiceRequest{Namespace: s.ref.Namespace, Name: s.ref.Name})
	if err != nil {
		return err
	}
	now := resp.GetService().GetMetadata()
	if (client.ServiceVersion{TemplateGeneration: now.GetTemplateGeneration(), UpdatedAt: now.GetUpdatedAt()}) == s.before {
		return nil
	}
	for _, ev := range s.held {
		// An instance that couldn't start is tried again from the service as it is
		// then. Older servers gave the retry's event the number of the version the
		// instance was first made from; current ones give the version it tried.
		retried := couldNotStart(ev) && later(ev.LastSeen, now.UpdatedAt)
		if ev.TemplateGeneration == now.TemplateGeneration || retried {
			w.report(s, ev)
		}
	}
	s.held = nil
	return nil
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
	if w.saidBy(s, ev.Message) {
		return
	}
	w.show(func(out io.Writer) {
		fmt.Fprintf(out, "  %s %s%s%s\n", format.Error("✗"), w.name(s, ev.Name), what, printable(ev.Message))
	})
}

// saidBy reports whether the cast's own error has that message, for that service.
func (w *crashWatcher) saidBy(s *watchedService, message string) bool {
	if w.err == nil {
		return false
	}
	text := w.err.Error()
	return strings.Contains(text, s.ref.Key()+" ") && strings.Contains(text, message)
}

// name says which namespace it is in, if the cast has several.
func (w *crashWatcher) name(s *watchedService, name string) string {
	if len(w.namespaces) > 1 {
		return s.ref.Namespace + "/" + name
	}
	return name
}

// summarize says after a failed cast how much failed, how to see more, and what
// it couldn't read.
func (w *crashWatcher) summarize() {
	for _, ns := range w.namespaces {
		problem := "Can't show why services in %s don't come up: %s"
		for _, name := range slices.Sorted(maps.Keys(ns.services)) {
			s := ns.services[name]
			w.summarizeService(s)
			if len(s.failed) > 0 {
				problem = "More may have failed in %s: %s"
			}
		}
		unread := ns.unknown()
		// A cast that the server refused, or couldn't take, has no failures to show.
		waited := errors.Is(w.err, client.ErrCastTimeout) || strings.Contains(w.err.Error(), "release verify")
		if unread != "" && waited {
			w.show(func(out io.Writer) {
				fmt.Fprintf(out, "  "+problem+"\n", ns.name, unread)
			})
		}
	}
}

// unknown says why failures may be missing, or "".
func (ns *watchedNamespace) unknown() string {
	switch {
	case ns.late:
		return "the server took too long to answer"
	case ns.blind != "":
		return ns.blind
	}
	return ns.unread
}

func (w *crashWatcher) summarizeService(s *watchedService) {
	var parts []string
	if n := len(s.failed); n > 1 {
		parts = append(parts, fmt.Sprintf("%d instances of %s failed during this cast.", n, w.name(s, s.ref.Name)))
	}
	if s.withLogs != nil {
		parts = append(parts, fmt.Sprintf("For the output of %s: rune logs %s -n %s",
			w.name(s, s.withLogs.Name), s.withLogs.Uid, s.ref.Namespace))
	}
	if len(parts) > 0 {
		w.show(func(out io.Writer) { fmt.Fprintf(out, "  %s\n", strings.Join(parts, " ")) })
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
	s = strings.TrimRight(strings.NewReplacer("\t", " ", "\n", " ").Replace(withoutCodes(s)), " ")
	if runes := []rune(s); len(runes) > crashLineLength {
		s = string(runes[:crashLineLength]) + "…"
	}
	return s
}

// withoutCodes removes what changes the terminal, such as colors, and keeps the
// lines.
func withoutCodes(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\t' && r != '\n' && !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, stripAnsiTable(s))
}

// castError is a failed cast's error that is safe to print. It can quote what a
// container was started with.
type castError struct{ error }

func (e castError) Error() string { return withoutCodes(e.error.Error()) }
func (e castError) Unwrap() error { return e.error }

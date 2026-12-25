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
	// begun is closed once the rest is set, and before of each service.
	begun  chan struct{}
	last   int64  // number of the last event read
	blind  string // why its events can't be followed, if so
	unread string // why the last read failed, if it did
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
// meantime. The error it returns is apply's, safe to print.
func watchCrashes(api *client.Client, services map[string]*types.Service, show func(func(io.Writer)), apply func() error) error {
	w := &crashWatcher{
		events:   generated.NewEventServiceClient(api.Conn()),
		services: generated.NewServiceServiceClient(api.Conn()),
		show:     show,
	}
	if err := w.watch(services, apply); err != nil {
		return castError{err}
	}
	return nil
}

func (w *crashWatcher) watch(services map[string]*types.Service, apply func() error) error {
	beginning, cancelBegin := context.WithCancel(context.Background())
	w.begin(beginning, services)
	defer func() {
		cancelBegin()
		// One can be renewing the login, whose new token must still be saved.
		for _, ns := range w.namespaces {
			<-ns.begun
		}
	}()
	before, cancelBefore := context.WithTimeout(context.Background(), crashTimeBefore)
	defer cancelBefore()
	w.wait(before)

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
		w.wait(after)
		w.poll(after)
		w.summarize()
	}
	return err
}

// begin starts to note, for each namespace, where its events end now and which
// version of each service there is. Listing services can take the server a few
// seconds, but it reads the versions first, so the cast may start meanwhile.
func (w *crashWatcher) begin(ctx context.Context, services map[string]*types.Service) {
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
		ns.services[svc.Name] = &watchedService{namespace: svc.Namespace, name: svc.Name,
			shown: map[string]bool{}, failed: map[string]bool{}}
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		ns := byName[name]
		w.namespaces = append(w.namespaces, ns)
		go func() {
			defer close(ns.begun)
			ns.blind = w.beginNamespace(ctx, ns)
		}()
	}
}

// wait returns when all namespaces have begun, or when ctx ends.
func (w *crashWatcher) wait(ctx context.Context) {
	for _, ns := range w.namespaces {
		select {
		case <-ns.begun:
		case <-ctx.Done():
			return
		}
	}
}

func (ns *watchedNamespace) hasBegun() bool {
	select {
	case <-ns.begun:
		return true
	default:
		return false
	}
}

func (w *crashWatcher) beginNamespace(ctx context.Context, ns *watchedNamespace) (blind string) {
	resp, err := w.events.ListEvents(ctx, &generated.ListEventsRequest{Namespace: ns.name, Limit: 1})
	if err != nil {
		return whyUnread(err)
	}
	if resp.LastSeq == nil {
		return serverTooOld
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

const serverTooOld = "the server is too old for that"

func whyUnread(err error) string {
	if status.Code(err) == codes.PermissionDenied {
		return "no permission to read events"
	}
	return "can't read events: " + printable(status.Convert(err).Message())
}

// poll shows what failed since the last time.
func (w *crashWatcher) poll(ctx context.Context) {
	for _, ns := range w.namespaces {
		if !ns.hasBegun() || ns.blind != "" {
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
	resp, err := w.events.ListEvents(ctx, &generated.ListEventsRequest{
		Namespace: ns.name, AfterSeq: &ns.last, Limit: crashEventLimit})
	if err != nil {
		ns.unread = whyUnread(err)
		return false // the next poll tries again
	}
	ns.unread = ""
	if resp.LastSeq == nil {
		ns.blind = serverTooOld
		return false
	}
	for _, ev := range resp.Events {
		if ev.Kind == "Instance" && ev.Service == "" {
			ns.blind = serverTooOld
			return false
		}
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
func (w *crashWatcher) settle(ctx context.Context, s *watchedService) error {
	if len(s.held) == 0 {
		return nil
	}
	resp, err := w.services.GetService(ctx, &generated.GetServiceRequest{Namespace: s.namespace, Name: s.name})
	if err != nil {
		return err
	}
	if resp.GetService().GetMetadata().GetUpdatedAt() == s.before.GetUpdatedAt() {
		return nil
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
	ref := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: s.namespace, Name: s.name}
	text := w.err.Error()
	return strings.Contains(text, ref.Key()+" ") && strings.Contains(text, message)
}

// name says which namespace it is in, if the cast has several.
func (w *crashWatcher) name(s *watchedService, name string) string {
	if len(w.namespaces) > 1 {
		return s.namespace + "/" + name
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
	case !ns.hasBegun():
		return "the server doesn't answer"
	case ns.blind != "":
		return ns.blind
	}
	return ns.unread
}

func (w *crashWatcher) summarizeService(s *watchedService) {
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

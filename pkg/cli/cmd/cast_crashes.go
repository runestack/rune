package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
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
	crashCallTimeout = 5 * time.Second
	// crashExtraTime is how much longer a cast may take, before and after.
	crashExtraTime  = 10 * time.Second
	crashLogLines   = 10
	crashLineLength = 300
	// crashReports is how many different failures are shown per service. One
	// that keeps crashing gets a new instance each time.
	crashReports = 3
	// silentLooks is how often a crashed instance without output is looked at
	// before it is shown. The reason why it couldn't start may follow.
	silentLooks = 4
)

// crashPollInterval is short, because a crashed instance is soon replaced.
// Tests lower it.
var crashPollInterval = 500 * time.Millisecond

// crashWatcher shows why a service doesn't come up while a cast waits for it.
// The server only says so once it gives up, if at all.
type crashWatcher struct {
	instances generated.InstanceServiceClient
	logs      generated.LogServiceClient
	services  []*watchedService
	show      func(print func(io.Writer))
}

type watchedService struct {
	namespace, name string
	// seen is what is known of each failed instance: when it last changed, for
	// one that couldn't start, or "" for one that crashed.
	seen   map[string]string
	silent map[string]int  // how often an instance without output was looked at
	shown  map[string]bool // failures, by what was printed
	failed int
	last   string // ID of the instance that failed last: its name may not find it any more
	denied bool   // the token may not list instances
}

// watchCrashes runs apply, and shows the instances of services that fail in
// the meantime. Failures from before don't count.
func watchCrashes(api *client.Client, services map[string]*types.Service, show func(func(io.Writer)), apply func() error) error {
	w := &crashWatcher{
		instances: generated.NewInstanceServiceClient(api.Conn()),
		logs:      generated.NewLogServiceClient(api.Conn()),
		show:      show,
	}
	for _, key := range slices.Sorted(maps.Keys(services)) {
		if s := services[key]; s.Scale > 0 {
			w.services = append(w.services, &watchedService{namespace: s.Namespace, name: s.Name,
				seen: map[string]string{}, silent: map[string]int{}, shown: map[string]bool{}})
		}
	}
	before, cancelBefore := context.WithTimeout(context.Background(), crashExtraTime)
	defer cancelBefore()
	for _, s := range w.services {
		for _, inst := range w.failing(before, s) {
			s.seen[inst.Id] = inst.UpdatedAt
		}
	}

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
				w.poll(ctx, false)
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
		w.poll(after, true)
		w.summarize()
	}
	return err
}

// failing lists the instances of a service that aren't up and have no
// container running. Asking for these states leaves out instances that are
// being stopped, and those that are up, which the server would measure.
func (w *crashWatcher) failing(ctx context.Context, s *watchedService) []*generated.Instance {
	var out []*generated.Instance
	for _, state := range []generated.InstanceStatus{
		generated.InstanceStatus_INSTANCE_STATUS_STARTING, generated.InstanceStatus_INSTANCE_STATUS_FAILED,
	} {
		if s.denied {
			return nil
		}
		callCtx, cancel := context.WithTimeout(ctx, crashCallTimeout)
		resp, err := w.instances.ListInstances(callCtx, &generated.ListInstancesRequest{
			Namespace: s.namespace, ServiceName: s.name, Status: state,
		})
		cancel()
		if err != nil {
			s.denied = status.Code(err) == codes.PermissionDenied
			continue
		}
		for _, inst := range resp.Instances {
			if inst.Status == generated.InstanceStatus_INSTANCE_STATUS_FAILED ||
				inst.Status == generated.InstanceStatus_INSTANCE_STATUS_STOPPED {
				out = append(out, inst)
			}
		}
	}
	return out
}

// poll shows what failed since the last time. last says that no other poll
// follows.
func (w *crashWatcher) poll(ctx context.Context, last bool) {
	for _, s := range w.services {
		for _, inst := range w.failing(ctx, s) {
			headline, lines := w.describe(ctx, s, inst, last)
			if headline == "" {
				continue
			}
			s.failed++
			s.last = inst.Id
			key := sameFailure(inst, lines)
			if s.shown[key] || len(s.shown) >= crashReports {
				continue
			}
			s.shown[key] = true
			w.show(func(out io.Writer) {
				fmt.Fprintf(out, "  %s %s: instance %s %s\n", format.Error("✗"), s.name, inst.Name, headline)
				for _, line := range lines {
					fmt.Fprintf(out, "      %s\n", line)
				}
			})
		}
	}
}

// describe says how an instance failed, or "" if that was said before or isn't
// certain yet.
func (w *crashWatcher) describe(ctx context.Context, s *watchedService, inst *generated.Instance, last bool) (string, []string) {
	changed, known := s.seen[inst.Id]
	if inst.FailureReason != "" && inst.FailedAt == "" {
		if known && changed == inst.UpdatedAt {
			return "", nil
		}
		s.seen[inst.Id] = inst.UpdatedAt
		return "can't start: " + printable(inst.StatusMessage), nil
	}
	if known {
		return "", nil
	}
	stopped := inst.Status == generated.InstanceStatus_INSTANCE_STATUS_STOPPED
	var lines []string
	if !stopped || s.silent[inst.Id] > 0 {
		lines = w.lastLines(ctx, inst)
	}
	if len(lines) == 0 && s.silent[inst.Id] < silentLooks && !last {
		s.silent[inst.Id]++
		return "", nil
	}
	headline := "crashed"
	switch {
	case inst.FailureReason != "":
		headline = "failed (" + inst.FailureReason + ")"
	case stopped:
		if len(lines) == 0 {
			return "", nil // not started yet, as far as can be told
		}
		headline = "exited"
	}
	s.seen[inst.Id] = ""
	if len(lines) == 0 {
		return headline + " without any output", nil
	}
	return headline + ". Its last output:", lines
}

func (w *crashWatcher) lastLines(ctx context.Context, inst *generated.Instance) []string {
	ctx, cancel := context.WithTimeout(ctx, crashCallTimeout)
	defer cancel()
	stream, err := w.logs.GetLogs(ctx, &generated.LogRequest{
		ResourceTarget: "instance/" + inst.Id, Namespace: inst.Namespace, Tail: crashLogLines, ShowLogs: true,
	})
	if err != nil {
		return nil
	}
	var lines []string
	for {
		resp, err := stream.Recv()
		if err != nil {
			break
		}
		for _, line := range strings.Split(resp.Content, "\n") {
			if line = printable(line); line != "" {
				lines = append(lines, line)
			}
		}
	}
	return lines[max(0, len(lines)-crashLogLines):]
}

// sameFailure is equal for failures that look the same. Output and errors can
// come in a different order each time, and have times and process IDs in them.
func sameFailure(inst *generated.Instance, lines []string) string {
	text := append([]string{inst.FailureReason}, lines...)
	if len(lines) == 0 {
		text = append(text, inst.StatusMessage)
	}
	for i, line := range text {
		text[i] = strings.Map(func(r rune) rune {
			if unicode.IsDigit(r) {
				return -1
			}
			return r
		}, line)
	}
	slices.Sort(text)
	return strings.Join(text, "\n")
}

// summarize says after a failed cast how often each service failed, and how to
// see more.
func (w *crashWatcher) summarize() {
	for _, s := range w.services {
		if s.failed == 0 {
			continue
		}
		times := "once"
		if s.failed > 1 {
			times = fmt.Sprintf("%d times", s.failed)
		}
		w.show(func(out io.Writer) {
			fmt.Fprintf(out, "  %s failed %s during this cast. For more: rune logs %s -n %s\n", s.name, times, s.last, s.namespace)
		})
	}
}

// printable makes output of a container safe to show: one line, of a limited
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

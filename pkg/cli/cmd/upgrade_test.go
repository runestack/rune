package cmd

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/upgrade"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWatchTimeoutDiagnosis(t *testing.T) {
	from, target := "v0.0.1-dev.147", "v0.0.1-dev.150"
	cases := []struct {
		name          string
		lastVersion   string
		lastReady     bool
		terminalEvent string
		wantSubstring string
	}{
		{"still starting", target, false, "", "hasn't finished starting"},
		{"rolled back", from, false, "UpgradeRolledBack: rolled-back v0.0.1-dev.147", "rolled back"},
		// The stager's UpgradeStaged is emitted on EVERY attempt before
		// the trigger exists, so only terminal events count — an empty
		// terminalEvent must diagnose "never applied", not fall through.
		{"no outcome recorded", from, false, "", "journalctl -u runed-upgrade"},
		{"failed closed", from, false, "UpgradeFailed: sha mismatch", "journalctl -u runed-upgrade"},
		{"given up on", target, true, "UpgradeRolledBack: rolled-back", "gave up on"},
		{"nobody answering", "", false, "", "isn't answering"},
	}
	for _, tc := range cases {
		err := watchTimeoutDiagnosis("prod", from, target, tc.lastVersion, tc.lastReady, tc.terminalEvent)
		if err == nil || !strings.Contains(err.Error(), tc.wantSubstring) {
			t.Fatalf("%s: got %v, want substring %q", tc.name, err, tc.wantSubstring)
		}
	}
}

func TestClassifyStageError(t *testing.T) {
	const target = "v0.0.1-dev.150"
	refused := func(reason, detail string) error {
		return status.Error(codes.FailedPrecondition, (&upgrade.PreconditionError{Reason: reason, Detail: detail}).Error())
	}
	for _, c := range []struct {
		name string
		err  error
		// What the CLI does: go on alone, stop, or (neither) watch the server.
		skipped, stop string
	}{
		{"not an admin", status.Error(codes.PermissionDenied, "denied"), "admin token", ""},
		{"no systemd", refused(upgrade.ReasonNoSystemd, "x"), "systemd", ""},
		{"reply lost to the restart", status.Error(codes.Unavailable, "gone"), "", ""},
		{"expired session", status.Error(codes.Unauthenticated, "expired"), "", "rune login"},
		{"old server", status.Error(codes.Unimplemented, "old"), "", "scripts/upgrade-server.sh | sudo bash -s -- --version " + target},
		{"units missing", refused(upgrade.ReasonUnitsMissing, "x"), "", "scripts/upgrade-server.sh | sudo bash -s -- --version " + target},
		{"units stopped", refused(upgrade.ReasonUnitsStopped, "x"), "", "sudo systemctl enable --now runed-upgrade.path"},
		{"downgrade not allowed", refused(upgrade.ReasonNeedsPermit, "x"), "", "echo " + target + " | sudo tee /etc/rune/allow-downgrade"},
		{"in progress", refused(upgrade.ReasonInProgress, "x"), "", "in progress"},
		{"host not ready", refused(upgrade.ReasonHost, "no runefile\x1b[2J\nRun this"), "", `The server says: "reason=host-not-ready: no runefile[2JRun this"`},
		{"anything else", status.Error(codes.Internal, "disk\x1b[2J"), "", `The server says: "disk[2J"`},
	} {
		skipped, err := classifyStageError(c.err, target)
		stop := ""
		if err != nil {
			stop = err.Error()
		}
		if (skipped == "") != (c.skipped == "") || !strings.Contains(skipped, c.skipped) ||
			(stop == "") != (c.stop == "") || !strings.Contains(stop, c.stop) {
			t.Errorf("%s: skipped %q, stop %q", c.name, skipped, stop)
		}
		if strings.Contains(stop, "--refresh-unit") {
			t.Errorf("%s: the command would overwrite the host's own unit settings", c.name)
		}
	}
}

// The diagnosis must not claim more than the evidence supports: an absent
// outcome means it was not recorded, which is not the same as an upgrade
// that never ran, and the journal is the record that settles it.
func TestWatchTimeoutDiagnosis_NamesTheHostAndDoesNotOverclaim(t *testing.T) {
	err := watchTimeoutDiagnosis("prod", "v0.0.1-dev.147", "v0.0.1-dev.150", "v0.0.1-dev.147", false, "")
	if err == nil {
		t.Fatal("expected a diagnosis")
	}
	msg := err.Error()
	if !strings.Contains(msg, "prod") {
		t.Fatalf("the diagnosis must name the host: %q", msg)
	}
	if strings.Contains(msg, "no upgrade was applied") {
		t.Fatalf("must not assert the apply never happened: %q", msg)
	}
	if !strings.Contains(msg, "journalctl -u runed-upgrade") {
		t.Fatalf("must point at the durable record: %q", msg)
	}
}

// A server whose answers the test sets.
type fakeServer struct {
	generated.UnimplementedHealthServiceServer
	generated.UnimplementedEventServiceServer
	generated.UnimplementedDescribeServiceServer
	version, event string
	staged         string // the target of the UpgradeStaged before event
	ready          *bool
	down           bool
	events         []*generated.Event // instead of event
	noEvents       bool               // ListEvents fails
	noAfterSeq     bool               // an older server: the newest events, no LastSeq
	noNode         codes.Code         // describing the node fails so
	noNodeID       bool               // the node is described without its ID
	noNodeEvents   codes.Code         // listing the node's events fails so
	noLatest       codes.Code         // listing the newest events fails so
}

// fakeNode is the fake server's node. Events without a kind are its own.
const fakeNode = "node-1"

func (f *fakeServer) Describe(_ context.Context, req *generated.DescribeRequest) (*generated.DescribeResponse, error) {
	if f.noNode != codes.OK {
		return nil, status.Error(f.noNode, "no node")
	}
	if req.GetKind() != "node" || req.GetName() != "local" {
		return nil, status.Error(codes.NotFound, "no such node")
	}
	id := []*generated.DescribeKV{{Key: "ID", Value: fakeNode}, {Key: "Address", Value: "10.0.0.1"}}
	if f.noNodeID {
		id = id[1:]
	}
	return &generated.DescribeResponse{Result: &generated.DescribeResult{Kind: "Node", Name: "box", Identity: id}}, nil
}

// nodeEventsLike answers a read for node/<name>: its newest events, at most
// 50 as the server keeps.
func nodeEventsLike(events []*generated.Event, req *generated.ListEventsRequest) *generated.ListEventsResponse {
	var out []*generated.Event
	for _, e := range events {
		if len(out) < min(int(req.GetLimit()), 50) && "node/"+fakeNode == req.GetFor() && (e.GetKind() == "" || e.GetKind() == "Node" && e.GetName() == fakeNode) {
			out = append(out, e)
		}
	}
	return &generated.ListEventsResponse{Events: out}
}

func (f *fakeServer) start(t *testing.T) (api *client.Client, stop func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	generated.RegisterHealthServiceServer(g, f)
	generated.RegisterEventServiceServer(g, f)
	generated.RegisterDescribeServiceServer(g, f)
	go func() { _ = g.Serve(l) }()
	t.Cleanup(g.Stop)
	api, err = client.NewClient(&client.ClientOptions{Address: l.Addr().String(), DialTimeout: 10 * time.Second, CallTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })
	return api, g.Stop
}

func (f *fakeServer) GetServerVersion(context.Context, *generated.GetServerVersionRequest) (*generated.GetServerVersionResponse, error) {
	return &generated.GetServerVersionResponse{Version: f.version, Ready: f.ready}, nil
}

func (f *fakeServer) ListEvents(_ context.Context, req *generated.ListEventsRequest) (*generated.ListEventsResponse, error) {
	if f.noEvents {
		return nil, status.Error(codes.Unavailable, "no events")
	}
	if f.noNodeEvents != codes.OK && req.GetFor() != "" {
		return nil, status.Error(f.noNodeEvents, "no node events")
	}
	if f.noLatest != codes.OK && req.GetFor() == "" && req.AfterSeq == nil {
		return nil, status.Error(f.noLatest, "no events")
	}
	if req.GetFor() != "" {
		return nodeEventsLike(f.events, req), nil
	}
	if f.events != nil && f.noAfterSeq {
		return &generated.ListEventsResponse{Events: f.events[:min(int(req.GetLimit()), len(f.events))]}, nil
	}
	if f.events != nil {
		return listLike(f.events, req), nil
	}
	if f.event == "" {
		return &generated.ListEventsResponse{}, nil
	}
	return &generated.ListEventsResponse{Events: []*generated.Event{{Seq: 2, Reason: f.event},
		{Seq: 1, Reason: "UpgradeStaged", Message: "Server upgrade to " + f.staged + " staged by admin; applying now"}}}, nil
}

// listLike answers as the server does: the newest first, or with AfterSeq,
// the oldest after it first; Limit at most. events is newest first.
func listLike(events []*generated.Event, req *generated.ListEventsRequest) *generated.ListEventsResponse {
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 100
	}
	var last int64
	if len(events) > 0 {
		last = events[0].GetSeq()
	}
	if req.AfterSeq == nil {
		return &generated.ListEventsResponse{Events: events[:min(limit, len(events))], LastSeq: &last}
	}
	var out []*generated.Event
	for i := len(events) - 1; i >= 0 && len(out) < limit; i-- {
		if events[i].GetSeq() > req.GetAfterSeq() {
			out = append(out, events[i])
		}
	}
	if len(out) > 0 {
		last = out[len(out)-1].GetSeq()
	}
	return &generated.ListEventsResponse{Events: out, LastSeq: &last}
}

// An outcome counts however many events a restart wrote after the staging.
func TestReadAttempt_ABusyRestart(t *testing.T) {
	const target = "v0.0.1-dev.151"
	events := []*generated.Event{{Seq: 2000, Reason: "UpgradeRolledBack", Message: "Server upgrade rolled-back: v0.0.1-dev.150 -> " + target}}
	for seq := int64(1999); seq > 1; seq-- {
		events = append(events, &generated.Event{Seq: seq, Reason: "Started"})
	}
	events = append(events, &generated.Event{Seq: 1, Reason: "UpgradeStaged", Message: "Server upgrade to " + target + " staged by admin; applying now"})
	api, _ := (&fakeServer{events: events}).start(t)
	if a := readAttempt(api, eventBaseline{}, target); !a.staged || !strings.HasPrefix(a.outcome, "UpgradeRolledBack") {
		t.Errorf("got %+v", a)
	}
}

// Success is only what the host has decided, or, from a release that has no
// events for it, a server that answers and keeps answering.
func TestServerWatch(t *testing.T) {
	const from, target = "v0.0.1-dev.150", "v0.0.1-dev.151"
	yes, no := true, false
	long := upgradeSettled + time.Second
	for _, c := range []struct {
		name   string
		server *fakeServer
		good   time.Duration
		done   bool
		err    string
	}{
		{"the old version still runs", &fakeServer{version: from, ready: &yes}, 0, false, ""},
		{"down", &fakeServer{down: true}, long, false, ""},
		{"up, not decided", &fakeServer{version: target, ready: &yes}, 0, false, ""},
		{"still starting", &fakeServer{version: target, ready: &no}, long, false, ""},
		{"kept", &fakeServer{version: target, ready: &yes, event: "UpgradeApplied"}, 0, true, ""},
		{"kept, with a note", &fakeServer{version: target, ready: &yes, event: "UpgradeAppliedWithNote"}, 0, true, ""},
		{"a release that says neither", &fakeServer{version: target}, long, true, ""},
		{"rolled back", &fakeServer{version: from, ready: &yes, event: "UpgradeRolledBack"}, 0, true, "UpgradeRolledBack"},
		{"failed", &fakeServer{version: from, ready: &yes, event: "UpgradeFailed"}, 0, true, "UpgradeFailed"},
		{"given up on, but still answering", &fakeServer{version: target, ready: &yes, event: "UpgradeRolledBack"}, long, true, "gave up on"},
		{"another attempt's outcome", &fakeServer{version: from, ready: &yes, events: []*generated.Event{
			{Seq: 2, Reason: "UpgradeRolledBack", Message: "Server upgrade rolled-back: " + from + " -> v0.0.1-dev.152"},
			{Seq: 1, Reason: "UpgradeStaged", Message: "Server upgrade to " + target + " staged by admin; applying now"}}}, 0, false, ""},
		{"an outcome with nothing staged", &fakeServer{version: from, ready: &yes, events: []*generated.Event{
			{Seq: 2, Reason: "UpgradeFailed", Message: "Server upgrade failed: " + from + " -> " + target}}}, 0, false, ""},
		{"refused while staging", &fakeServer{version: from, ready: &yes, events: []*generated.Event{
			{Seq: 2, Reason: "UpgradeNotStaged", Message: "Server upgrade requested by admin to " + target + " wasn't staged: reason=host-not-ready: the disk is full"}}}, 0, true, "disk is full"},
		{"another target refused", &fakeServer{version: from, ready: &yes, events: []*generated.Event{
			{Seq: 2, Reason: "UpgradeNotStaged", Message: "Server upgrade requested by bob to v0.0.1-dev.152 wasn't staged: reason=host-not-ready: the disk is full"}}}, 0, false, ""},
		{"failed before the version was known", &fakeServer{version: from, ready: &yes, event: "UpgradeFailed"}, 0, true, "UpgradeFailed"},
		{"another request, refused while this one stages", &fakeServer{version: from, ready: &yes, events: []*generated.Event{
			{Seq: 2, Reason: "UpgradeNotStaged", Message: "Server upgrade requested by bob to " + target + " wasn't staged: reason=upgrade-in-progress: staging " + target}}}, 0, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.server.staged = target
			api, stop := c.server.start(t)
			if c.server.down {
				stop()
			}
			w := serverWatch{api: api, from: from, target: target, version: from}
			if c.good > 0 {
				w.goodSince = time.Now().Add(-c.good)
			}
			done, err := w.poll(t.Context(), true)
			if done != c.done || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Errorf("done %v, %v", done, err)
			}
			if c.server.down && w.version != "" {
				t.Errorf("says that a server which is down reports %s", w.version)
			}
		})
	}
}

func TestLaterOf(t *testing.T) {
	now := time.Now()
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	for _, c := range [][4]int{{12, 7, 27, 12}, {12, 20, 27, 20}, {20, 29, 27, 27}} {
		if got := laterOf(at(c[0]), at(c[1]), at(c[2])); !got.Equal(at(c[3])) {
			t.Errorf("%v: got %s", c, got.Sub(now))
		}
	}
}

// A server that answers as the target may still go back to the old version.
func TestCheckDecided(t *testing.T) {
	const target = "v0.0.1-dev.161"
	yes, no := true, false
	event := func(seq int64, reason, version string, ago time.Duration) *generated.Event {
		return &generated.Event{Seq: seq, Reason: reason, LastSeen: time.Now().Add(-ago).UTC().Format(time.RFC3339),
			Message: "Server upgrade to " + version + " staged by admin; applying now"}
	}
	for _, c := range []struct {
		name      string
		ready     *bool
		events    []*generated.Event // newest first, as the server sends them
		undecided bool
		err       string
	}{
		{"no upgrade", &yes, nil, false, ""},
		{"a release that doesn't report ready", nil, nil, false, ""},
		{"still starting", &no, nil, true, ""},
		{"not decided yet", &yes, []*generated.Event{event(2, "UpgradeStaged", target, time.Minute)}, true, ""},
		{"kept", &yes, []*generated.Event{event(3, "UpgradeApplied", target, time.Minute), event(2, "UpgradeStaged", target, 2*time.Minute)}, false, ""},
		{"staged again after a failure", &yes, []*generated.Event{event(4, "UpgradeStaged", target, time.Minute), event(3, "UpgradeFailed", target, time.Hour)}, true, ""},
		{"the outcome was lost", &yes, []*generated.Event{event(2, "UpgradeStaged", target, 48*time.Hour)}, false, ""},
		{"on its way to another version", &yes, []*generated.Event{event(2, "UpgradeStaged", "v0.0.1-dev.162", time.Minute)}, false, "in progress"},
	} {
		t.Run(c.name, func(t *testing.T) {
			api, _ := (&fakeServer{events: c.events}).start(t)
			p := upgradePlan{target: target, server: &generated.GetServerVersionResponse{Version: target, Ready: c.ready}}
			err := p.checkDecided(api)
			if p.undecided != c.undecided || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Errorf("undecided %v, %v", p.undecided, err)
			}
		})
	}
}

// Releases after the last that doesn't report whether the host kept it.
const joinFrom, joinTarget = "v0.0.1-dev.160", "v0.0.1-dev.161"

func joinAt(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }

func joinStaging(seq int64) *generated.Event {
	return &generated.Event{Seq: seq, Reason: "UpgradeStaged", LastSeen: joinAt(time.Minute),
		Message: "Server upgrade to " + joinTarget + " staged by admin; applying now (the server will restart)"}
}

func joinOutcome(seq int64, reason string, ago time.Duration) *generated.Event {
	word := map[string]string{"UpgradeRolledBack": "rolled-back", "UpgradeApplied": "success"}[reason]
	return &generated.Event{Seq: seq, Reason: reason, LastSeen: joinAt(ago), Message: "Server upgrade " + word + ": " + joinFrom + " -> " + joinTarget}
}

// joinNoise returns events first..last of a kind, newest first, last seen ago.
// Of kind "", they are the node's own.
func joinNoise(kind string, first, last int64, ago time.Duration) []*generated.Event {
	var out []*generated.Event
	for s := last; s >= first; s-- {
		out = append(out, &generated.Event{Seq: s, Kind: kind, Name: "web-1", Reason: "Started", LastSeen: joinAt(ago)})
	}
	return out
}

// joinCheck runs checkDecided against a server that answers as the target,
// with events newest first.
func joinCheck(t *testing.T, events []*generated.Event, noAfterSeq bool) (upgradePlan, error) {
	t.Helper()
	yes := true
	api, _ := (&fakeServer{events: events, noAfterSeq: noAfterSeq}).start(t)
	p := upgradePlan{target: joinTarget, server: &generated.GetServerVersionResponse{Version: joinTarget, Ready: &yes}}
	return p, p.checkDecided(api)
}

// joinUpgrade joins an upgrade to the target that is staged and undecided,
// after an older attempt that rolled back.
func joinUpgrade(t *testing.T, staged, older *generated.Event, noAfterSeq bool) eventBaseline {
	t.Helper()
	p, err := joinCheck(t, []*generated.Event{staged, older}, noAfterSeq)
	if err != nil || !p.undecided {
		t.Fatalf("not joined: %v %v", p.undecided, err)
	}
	return p.since
}

// joinPoll polls once from that baseline as a joined watch does, not knowing
// the version it came from, with the target answering well for goodFor.
func joinPoll(t *testing.T, since eventBaseline, version string, events []*generated.Event, noAfterSeq bool, goodFor ...time.Duration) (bool, error) {
	t.Helper()
	yes := true
	api, _ := (&fakeServer{version: version, ready: &yes, events: events, noAfterSeq: noAfterSeq}).start(t)
	good := time.Now()
	for _, d := range goodFor {
		good = good.Add(-d)
	}
	w := serverWatch{api: api, from: "", target: joinTarget, version: joinTarget, since: since, goodSince: good, cameUp: true}
	return w.poll(t.Context(), true)
}

// A second rune upgrade that joins one in progress decides from the host's
// outcome, never an older attempt's for the same target. checkDecided and
// readAttempt were each right alone, so the join goes through both.
func TestUpgrade_JoinedSeesTheHostsOutcome(t *testing.T) {
	older := joinOutcome(5, "UpgradeRolledBack", time.Hour)
	since := joinUpgrade(t, joinStaging(7), older, false)

	rolledBack := joinOutcome(9, "UpgradeRolledBack", 0)
	rolledBack.Message += " (stopped 9s after it was ready)"
	done, err := joinPoll(t, since, joinFrom, []*generated.Event{rolledBack, joinStaging(7), older}, false)
	for _, want := range []string{"rolled back to " + joinFrom, "wrote meanwhile is kept", "stopped 9s after it was ready"} {
		if !done || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("rolled back, want %q: %v %v", want, done, err)
		}
	}
	if done, err := joinPoll(t, since, joinTarget, []*generated.Event{joinOutcome(9, "UpgradeApplied", 0), joinStaging(7), older}, false); !done || err != nil {
		t.Fatalf("kept: %v %v", done, err)
	}
	if done, err := joinPoll(t, since, joinTarget, []*generated.Event{joinStaging(7), older}, false); done {
		t.Fatalf("decided from an older attempt's outcome: %v", err)
	}
	events := append([]*generated.Event{joinOutcome(2009, "UpgradeApplied", 0)}, joinNoise("Instance", 8, 2008, 30*time.Second)...)
	if done, err := joinPoll(t, since, joinTarget, append(events, joinStaging(7), older), false); !done || err != nil {
		t.Fatalf("the outcome pages after the staging: %v %v", done, err)
	}
	// Not knowing where it came from, it doesn't count staying up as kept.
	if done, err := joinPoll(t, since, joinTarget, []*generated.Event{joinStaging(7), older}, false, upgradeSettled+time.Minute); done {
		t.Fatalf("kept by staying up: %v", err)
	}
}

// The staging is found among the node's own events, however many others a
// restart wrote, and where they can't be read, the CLI says it can't tell, and
// whether trying again helps.
func TestUpgrade_JoinFindsTheStaging(t *testing.T) {
	older := joinOutcome(50, "UpgradeRolledBack", 2*time.Hour)
	instances := func(first, last int64) []*generated.Event { return joinNoise("Instance", first, last, 30*time.Second) }
	cantTell := func(t *testing.T, what string, events []*generated.Event, f fakeServer, why string) {
		t.Helper()
		f.events = events
		yes := true
		api, _ := f.start(t)
		p := upgradePlan{target: joinTarget, server: &generated.GetServerVersionResponse{Version: joinTarget, Ready: &yes}}
		var unknown cantTellError
		if err := p.checkDecided(api); !errors.As(err, &unknown) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", what, err)
		}
	}

	// 1001 events of other resources after the staging.
	p, err := joinCheck(t, append(instances(8, 1008), joinStaging(7), joinOutcome(5, "UpgradeRolledBack", 2*time.Hour)), false)
	if err != nil || !p.undecided {
		t.Fatalf("1001 events after it: %v %v", p.undecided, err)
	}
	// More than 5000 before it: the outcome is read from the staging on, by number.
	before := append(append([]*generated.Event{joinStaging(6001)}, instances(51, 6000)...), older)
	if p, err = joinCheck(t, before, false); err != nil || !p.undecided {
		t.Fatalf("5950 events before it: %v %v", p.undecided, err)
	}
	if done, err := joinPoll(t, p.since, joinTarget, append([]*generated.Event{joinOutcome(6002, "UpgradeApplied", 0)}, before...), false); !done || err != nil {
		t.Fatalf("the outcome after 5950 events: %v %v", done, err)
	}

	// A staging older than any watch is decided: no join, readiness counts.
	stale := joinStaging(7)
	stale.LastSeen = joinAt(2 * time.Hour)
	if p, err := joinCheck(t, []*generated.Event{stale}, false); err != nil || p.undecided {
		t.Fatalf("a staging 2h old: %v %v", p.undecided, err)
	}

	again := "try again in a few minutes"
	cantTell(t, "the node can't be named", []*generated.Event{joinStaging(7)}, fakeServer{noNode: codes.Unavailable}, again)
	cantTell(t, "the node has no ID", []*generated.Event{joinStaging(7)}, fakeServer{noNodeID: true}, "can't list its node's events")
	cantTell(t, "the node's events can't be read", []*generated.Event{joinStaging(7)}, fakeServer{noNodeEvents: codes.Unavailable}, again)
	cantTell(t, "the token may not read events", []*generated.Event{joinStaging(7)}, fakeServer{noNodeEvents: codes.PermissionDenied}, "an admin token can")
	cantTell(t, "the newest event can't be read", nil, fakeServer{noLatest: codes.Unavailable}, again)

	// A staging whose time can't be read gives no baseline to join from.
	if _, ok := justBefore(&generated.Event{Reason: "UpgradeStaged", LastSeen: "soon"}); ok {
		t.Fatal("joined from an unreadable time")
	}
}

// A silent release is joined like any other while the host watches it, and
// only one too old to name its node goes by readiness alone.
func TestCheckDecided_SilentReleases(t *testing.T) {
	staged := func(target string) []*generated.Event {
		return []*generated.Event{{Seq: 7, Reason: "UpgradeStaged", LastSeen: joinAt(time.Minute),
			Message: "Server upgrade to " + target + " staged by admin; applying now (the server will restart)"}}
	}
	for _, c := range []struct {
		name, target string
		f            fakeServer
		undecided    bool
		cantTell     bool
	}{
		{"just downgraded to the last silent", lastSilentRelease, fakeServer{events: staged(lastSilentRelease)}, true, false},
		{"just upgraded to the first reporting", "v0.0.1-dev.154", fakeServer{events: staged("v0.0.1-dev.154")}, true, false},
		{"the last silent, calm", lastSilentRelease, fakeServer{events: []*generated.Event{}}, false, false},
		{"too old to name its node", "v0.0.1-dev.146", fakeServer{noNode: codes.Unimplemented}, false, false},
		{"the last silent, without the node", lastSilentRelease, fakeServer{noNode: codes.NotFound}, false, false},
		{"the last silent, events unreadable", lastSilentRelease, fakeServer{noNodeEvents: codes.Unavailable}, false, true},
		{"the first reporting, too old to name its node", "v0.0.1-dev.154", fakeServer{noNode: codes.Unimplemented}, false, true},
	} {
		api, _ := c.f.start(t)
		p := upgradePlan{target: c.target, server: &generated.GetServerVersionResponse{Version: c.target}}
		err := p.checkDecided(api)
		var unknown cantTellError
		if p.undecided != c.undecided || errors.As(err, &unknown) != c.cantTell || (err != nil && !c.cantTell) {
			t.Errorf("%s: undecided %v, %v", c.name, p.undecided, err)
		}
	}
	// A joined downgrade to it ends once it stayed up, as it reports nothing.
	yes := true
	server := &fakeServer{version: lastSilentRelease, ready: &yes, events: staged(lastSilentRelease)}
	api, _ := server.start(t)
	p := upgradePlan{target: lastSilentRelease, server: &generated.GetServerVersionResponse{Version: lastSilentRelease}}
	if err := p.checkDecided(api); err != nil || !p.undecided {
		t.Fatalf("not joined: %v %v", p.undecided, err)
	}
	for _, c := range []struct {
		up   time.Duration
		done bool
	}{{time.Minute, false}, {upgradeSettled + time.Second, true}} {
		w := serverWatch{api: api, from: "", target: lastSilentRelease, version: lastSilentRelease, since: p.since, goodSince: time.Now().Add(-c.up), cameUp: true}
		if done, err := w.poll(t.Context(), true); done != c.done || err != nil {
			t.Fatalf("up for %s: %v %v", c.up, done, err)
		}
	}
}

// When it can't tell about the server, the CLI is upgraded, the run says why
// once without suggesting --client, and ends non-zero.
func TestUpgradePlan_LastWord(t *testing.T) {
	p := upgradePlan{target: joinTarget, server: &generated.GetServerVersionResponse{Version: joinFrom},
		serverUnknown: cantTellError{target: joinTarget, why: "its events can't be read now; try again in a few minutes"}}
	err := p.lastWord("")
	if err == nil || !strings.Contains(err.Error(), "the CLI is on "+joinTarget) || !strings.Contains(err.Error(), "try again") || strings.Contains(err.Error(), "--client") {
		t.Fatalf("can't tell: %v", err)
	}
	if strings.Contains(p.serverUnknown.Error(), "--client") {
		t.Fatalf("suggests --client while doing it: %v", p.serverUnknown)
	}
	p.serverUnknown = nil
	if err := p.lastWord("you need an admin token"); err != nil {
		t.Fatalf("skipped: %v", err)
	}
	if err := p.lastWord(""); err != nil {
		t.Fatalf("done: %v", err)
	}
}

// A plain upgrade reads the newest event before it stages anything, and says
// whether trying again helps when it can't.
func TestUpgradeServer_EventsUnreadable(t *testing.T) {
	server := &generated.GetServerVersionResponse{Version: joinFrom, Os: "linux", Arch: "amd64"}
	sums := upgrade.Checksums{upgrade.ServerAsset("amd64"): strings.Repeat("a", 64)}
	for _, c := range []struct {
		code          codes.Code
		skipped, hard string
	}{
		{codes.Unavailable, "", "nothing was staged. Try again"},
		{codes.PermissionDenied, "an admin token can", ""},
		{codes.Unimplemented, "", "too old to upgrade itself"},
	} {
		api, _ := (&fakeServer{noLatest: c.code}).start(t)
		skipped, err := upgradeServer(t.Context(), api, server, sums, joinTarget)
		if !strings.Contains(skipped, c.skipped) || (skipped == "") != (c.skipped == "") ||
			(err == nil) != (c.hard == "") || (err != nil && !strings.Contains(err.Error(), c.hard)) {
			t.Errorf("%v: %q %v", c.code, skipped, err)
		}
	}
}

// Not being able to tell about the server doesn't hold back the CLI.
func TestUpgradePlan_CLIGoesOn(t *testing.T) {
	unknown := cantTellError{target: joinTarget}
	for _, c := range []struct {
		name                  string
		err                   error
		clientAtTarget, onlyS bool
		want                  bool
	}{
		{"can't tell", unknown, false, false, true},
		{"the CLI is at the target already", unknown, true, false, false},
		{"--server", unknown, false, true, false},
		{"another upgrade in progress", errors.New("another upgrade is in progress on the server"), false, false, false},
	} {
		p := upgradePlan{target: joinTarget, clientAtTarget: c.clientAtTarget}
		if got := p.cliGoesOn(c.err, c.onlyS); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// A server whose events carry no number: the staging counts by when it was
// last seen, and an older attempt's outcome still doesn't.
func TestUpgrade_JoinedWithoutEventNumbers(t *testing.T) {
	staged, older := joinStaging(0), joinOutcome(0, "UpgradeRolledBack", time.Hour)
	since := joinUpgrade(t, staged, older, true)
	if done, err := joinPoll(t, since, joinTarget, []*generated.Event{staged, older}, true); done {
		t.Fatalf("decided from the older outcome: %v", err)
	}
	done, err := joinPoll(t, since, joinFrom, []*generated.Event{joinOutcome(0, "UpgradeRolledBack", 0), staged, older}, true)
	if !done || err == nil || !strings.Contains(err.Error(), "rolled back to "+joinFrom) {
		t.Fatalf("rolled back: %v %v", done, err)
	}
}

// Staying up is no decision while the host can still report one: a restart
// too short for the CLI to see makes it roll back after the CLI's own wait.
func TestServerWatch_WaitsForTheHost(t *testing.T) {
	const from, target, silent = "v0.0.1-dev.160", "v0.0.1-dev.161", "v0.0.1-dev.150"
	yes := true
	staged := &generated.Event{Seq: 1, Reason: "UpgradeStaged", Message: "Server upgrade to " + target + " staged by admin; applying now"}
	server := &fakeServer{version: target, ready: &yes, events: []*generated.Event{staged}}
	api, _ := server.start(t)
	w := serverWatch{api: api, from: from, target: target, version: target, goodSince: time.Now().Add(-upgradeSettled - time.Minute), cameUp: true}
	if done, err := w.poll(t.Context(), true); done || err != nil {
		t.Fatalf("decided without the host: %v %v", done, err)
	}
	server.events = []*generated.Event{{Seq: 2, Reason: "UpgradeRolledBack", Message: "Server upgrade rolled-back: " + from + " -> " + target}, staged}
	if done, err := w.poll(t.Context(), true); !done || err == nil || !strings.Contains(err.Error(), "UpgradeRolledBack") {
		t.Fatalf("the rollback: %v %v", done, err)
	}

	// A release that reports nothing counts as kept once it stayed up, and one
	// that reports is waited for, whichever way it went, and also by a run that
	// joined and doesn't know where it came from.
	for _, c := range []struct {
		from, to string
		kept     bool
	}{{target, silent, true}, {"", silent, true}, {target, from, false}, {"", from, false}} {
		server.events = []*generated.Event{{Seq: 1, Reason: "UpgradeStaged", Message: "Server upgrade to " + c.to + " staged by admin; applying now"}}
		server.version = c.to
		w = serverWatch{api: api, from: c.from, target: c.to, version: c.to, goodSince: time.Now().Add(-upgradeSettled - time.Second), cameUp: true}
		if done, err := w.poll(t.Context(), true); done != c.kept || err != nil {
			t.Fatalf("from %q down to %s, stayed up: %v %v", c.from, c.to, done, err)
		}
	}

	// Without events, nobody can say.
	server.noEvents, server.version = true, silent
	w = serverWatch{api: api, from: target, target: silent, version: silent, goodSince: time.Now().Add(-upgradeSettled - time.Second), cameUp: true}
	if done, err := w.poll(t.Context(), true); !done || err == nil || !strings.Contains(err.Error(), "isn't known") {
		t.Fatalf("no events: %v %v", done, err)
	}
}

// A runed that restarts while staging comes back with nothing to apply, and
// no outcome will follow.
func TestServerWatch_RestartWhileStaging(t *testing.T) {
	const from, target = "v0.0.1-dev.150", "v0.0.1-dev.151"
	yes, no := true, false
	server := &fakeServer{version: from, ready: &no, events: []*generated.Event{
		{Seq: 1, Reason: "UpgradeRolledBack", Message: "Server upgrade rolled-back: v0.0.1-dev.149 -> " + target}}}
	api, _ := server.start(t)
	w := serverWatch{api: api, from: from, target: target, since: eventBaseline{seq: 0}}
	if done, err := w.poll(t.Context(), false); done || err != nil {
		t.Fatalf("still starting: %v %v", done, err)
	}
	server.ready = &yes
	var err error
	for i := 0; i < 3; i++ {
		var done bool
		if done, err = w.poll(t.Context(), false); done != (i == 2) {
			t.Fatalf("look %d: done %v, %v", i, done, err)
		}
	}
	if err == nil || !strings.Contains(err.Error(), "restarted before it had staged") {
		t.Fatalf("got %v", err)
	}
}

// A restart can fit between two looks, so the CLI sees only that the server
// stopped answering and the old version came back. It then reads the server's
// record, which a runed that restarted while staging writes at its next start,
// but a dropped connection alone doesn't end the wait.
func TestServerWatch_RestartBetweenLooks(t *testing.T) {
	const from, target = "v0.0.1-dev.150", "v0.0.1-dev.151"
	yes := true
	server := &fakeServer{version: from, ready: &yes, events: []*generated.Event{}}
	api, _ := server.start(t)
	w := serverWatch{api: api, from: from, target: target}
	w.silent()
	for i := range 5 {
		if done, err := w.poll(t.Context(), false); done {
			t.Fatalf("look %d ended the wait on a dropped connection: %v", i, err)
		}
	}
	server.events = []*generated.Event{{Seq: 1, Reason: "UpgradeStaged", Message: "Server upgrade to " + target + " staged by admin; applying now"}}
	for i := range 5 {
		if done, err := w.poll(t.Context(), false); done {
			t.Fatalf("look %d ended the wait with the staging visible: %v", i, err)
		}
	}

	server.events = []*generated.Event{{Seq: 1, Reason: "UpgradeNotStaged",
		Message: "Server upgrade requested by admin to " + target + " wasn't staged: runed restarted while staging it, so nothing changed"}}
	w = serverWatch{api: api, from: from, target: target}
	w.silent()
	done, err := w.poll(t.Context(), false)
	if !done || err == nil || !strings.Contains(err.Error(), "didn't stage "+target) || !strings.Contains(err.Error(), "Retry:") {
		t.Fatalf("got %v %v", done, err)
	}
}

// A server that answers but is still starting isn't down.
func TestServerWatch_DownFor(t *testing.T) {
	no := false
	server := &fakeServer{version: "v0.0.1-dev.151", ready: &no}
	api, _ := server.start(t)
	now := time.Now()
	w := serverWatch{api: api, target: "v0.0.1-dev.151", downSince: now.Add(-4 * time.Minute), silentSince: now.Add(-3 * time.Second)}
	for range 2 {
		if _, err := w.poll(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	server.ready = nil
	if _, err := w.poll(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if s := int(w.downFor.Seconds()); s < 3 || s > 10 {
		t.Errorf("down for %s, want about 3s", w.downFor)
	}
}

package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/upgrade"
	"github.com/runestack/rune/pkg/version"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type upgradeOptions struct {
	clientOnly bool
	serverOnly bool
	yes        bool
}

// Timing. The stage RPC must outlive the server's ~4-minute CDN-504 retry
// budget: the default 30s call timeout would cancel the download before the
// retry ever ran. The watch deadline is derived from the applier's worst
// case — checksum fetch (up to 4m) + swap + verify (3m) + watching the new
// version (1m) + a rollback restart and its verify (1m) — with margin for two
// stops that take systemd's full 90 s. While the new server answers but is
// still starting, the host waits longer, and so does the CLI.
// All are deliberately constants, not flags: on expiry the output names what to
// check.
const (
	upgradeStageTimeout  = 6 * time.Minute
	upgradeWatchDeadline = 13 * time.Minute
	// After the new server last answered as still starting: the host may wait
	// three more minutes, watch it for one, and then roll back.
	upgradeStartingGrace = 8 * time.Minute
	upgradeWatchLimit    = upgradeWatchDeadline + upgrade.StartingBudget
)

func newUpgradeCmd() *cobra.Command {
	opts := &upgradeOptions{}
	cmd := &cobra.Command{
		Use:   "upgrade [version]",
		Short: "Upgrade Rune itself — the connected server, then this CLI",
		Long: `Upgrade Rune itself (server and CLI) to a published release.
To update a service, cast it.

With no version, upgrades to the newest release. The server is upgraded
first and verified healthy before the CLI replaces its own binary, so a
failed server upgrade does not leave a newer CLI against an older server.

A server must be set up for this once, by install-server.sh or
upgrade-server.sh of a release that has it. If it isn't, the command to run on
the host is printed.

Going to an older version is possible too. On the server, root must allow each
downgrade once; if it hasn't, the command to run is printed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 1 && args[0] != "latest" {
				target = args[0]
				// Catch the one plausible misreading at the moment it
				// happens: someone reaching for `rune upgrade <service>`.
				if _, err := upgrade.ParseVersion(target); err != nil {
					return fmt.Errorf("%q is not a release version — `rune upgrade` updates Rune itself (server and CLI); to update a service, use `rune cast`", target)
				}
			}
			if opts.clientOnly && opts.serverOnly {
				return fmt.Errorf("--client and --server are mutually exclusive")
			}
			return runUpgrade(cmd.Context(), opts, target)
		},
	}
	cmd.Flags().BoolVar(&opts.clientOnly, "client", false, "Upgrade only this CLI")
	cmd.Flags().BoolVar(&opts.serverOnly, "server", false, "Upgrade only the connected server")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Skip confirmation prompts")
	return cmd
}

// upgradePlan is what one invocation decided to do, shared across the
// plan/confirm/execute steps.
type upgradePlan struct {
	target         string
	checksums      upgrade.Checksums
	server         *generated.GetServerVersionResponse
	doServer       bool // a server half will run
	serverAtTarget bool
	clientAtTarget bool
	// undecided: the server already answers as target, but is still starting, or
	// the host hasn't decided yet whether to keep it. since is when that began.
	undecided bool
	since     eventBaseline
	// serverUnknown: whether the host keeps the target can't be told yet; the
	// CLI is upgraded all the same.
	serverUnknown error
}

func runUpgrade(ctx context.Context, opts *upgradeOptions, target string) error {
	hc := &http.Client{Timeout: 2 * time.Minute}

	// Probe the server unless the user scoped this to the client. An
	// unreachable or unconfigured server degrades to a client-only
	// upgrade — most CLI users on a team are not the operator.
	var server *generated.GetServerVersionResponse
	var api *client.Client
	if !opts.clientOnly {
		server, api = probeServerVersion()
		if server == nil {
			if opts.serverOnly {
				return fmt.Errorf("no reachable server: check your context (rune context list) or drop --server")
			}
			fmt.Println("No reachable server context — upgrading the CLI only.")
		}
	}
	if api != nil {
		defer api.Close()
	}

	plan, err := buildUpgradePlan(ctx, hc, api, opts, server, target)
	if err != nil {
		return err
	}
	if plan == nil {
		fmt.Println("Already up to date.")
		return nil
	}
	if err := confirmUpgradePlan(plan, opts); err != nil {
		return err
	}
	return executeUpgradePlan(ctx, hc, api, plan, opts)
}

// newestRelease is the newest one whose assets are fully uploaded: release
// creation and asset upload are not atomic, and GitHub's /releases/latest would
// exclude prereleases (i.e. every current Rune release) entirely.
func newestRelease(ctx context.Context, hc *http.Client, server *generated.GetServerVersionResponse) (string, error) {
	if _, err := upgrade.ParseVersion(version.Version); err != nil && server == nil {
		return "", fmt.Errorf("this CLI reports version %q (a from-source build), so \"newest\" has no baseline — pass an explicit version", version.Version)
	}
	required := []string{upgrade.CLIAsset(runtime.GOOS, runtime.GOARCH)}
	if server != nil {
		required = append(required, upgrade.ServerAsset(server.GetArch()))
	}
	newest, err := upgrade.ResolveNewest(ctx, hc, required...)
	if err != nil {
		return "", fmt.Errorf("resolving the newest release: %w", err)
	}
	return newest, nil
}

func buildUpgradePlan(ctx context.Context, hc *http.Client, api *client.Client, opts *upgradeOptions, server *generated.GetServerVersionResponse, target string) (*upgradePlan, error) {
	clientVer := version.Version

	if target == "" {
		var err error
		if target, err = newestRelease(ctx, hc, server); err != nil {
			return nil, err
		}
	}
	if err := upgrade.CheckTarget(target); err != nil {
		return nil, err
	}
	checksums, err := upgrade.FetchChecksums(ctx, hc, target)
	if err != nil {
		return nil, err
	}

	plan := &upgradePlan{
		target:         target,
		checksums:      checksums,
		server:         server,
		doServer:       server != nil && !opts.clientOnly,
		serverAtTarget: server != nil && server.GetVersion() == target,
		clientAtTarget: clientVer == target,
	}

	fmt.Printf("Client  %s (%s/%s)\n", clientVer, runtime.GOOS, runtime.GOARCH)
	if plan.doServer {
		fmt.Printf("Server  %s (%s/%s) — context %q\n", server.GetVersion(), server.GetOs(), server.GetArch(), upgradeContextName())
	}
	fmt.Printf("Target  %s\n\n", target)

	if plan.doServer && plan.serverAtTarget {
		if err := plan.checkDecided(api); err != nil {
			if !plan.cliGoesOn(err, opts.serverOnly) {
				return nil, err
			}
			plan.serverUnknown = err
		}
	}
	if (!plan.doServer || plan.serverAtTarget) && !plan.undecided && plan.serverUnknown == nil && (plan.clientAtTarget || opts.serverOnly) {
		return nil, nil // nothing to do
	}
	return plan, nil
}

// checkDecided finds out whether a server that already answers as the target is
// there to stay.
func (p *upgradePlan) checkDecided(api *client.Client) error {
	events, err := nodeEvents(api)
	if err != nil {
		if code := status.Code(err); !reportsOutcome(p.target) && (code == codes.Unimplemented || code == codes.NotFound) {
			// Releases before dev.147 can't name their node, so a downgrade to
			// one that the host still watches looks like a calm server: a
			// second rune upgrade then reports it as done.
			p.undecided = p.server.Ready != nil && !p.server.GetReady()
			return nil
		}
		return cantTellError{target: p.target, why: whyNoEvents(err)}
	}
	staged, age := unfinishedUpgrade(events)
	switch {
	case staged == nil || age > upgradeWatchLimit:
		// The host has decided about any staging this old.
		p.undecided = p.server.Ready != nil && !p.server.GetReady()
		if p.since, err = eventSeqBaseline(api); err != nil {
			return cantTellError{target: p.target, why: whyNoEvents(err)}
		}
	case strings.Contains(staged.GetMessage(), "upgrade to "+p.target+" "):
		since, ok := justBefore(staged)
		if !ok {
			return cantTellError{target: p.target, why: "the server's record of the upgrade has no readable time"}
		}
		p.undecided, p.since = true, since
	default:
		return errors.New("another upgrade is in progress on the server; wait for it, then retry")
	}
	return nil
}

// cliGoesOn reports whether the CLI upgrades itself although checkDecided
// failed: when it only can't tell yet, and there is a CLI to upgrade.
func (p *upgradePlan) cliGoesOn(err error, serverOnly bool) bool {
	var unknown cantTellError
	return errors.As(err, &unknown) && !p.clientAtTarget && !serverOnly
}

// cantTellError says that whether the host keeps the server's version can't
// be told, and why. It doesn't stop the CLI from upgrading itself.
type cantTellError struct{ target, why string }

func (e cantTellError) Error() string {
	return fmt.Sprintf("the server answers as %s, but whether the host keeps it can't be told: %s", e.target, e.why)
}

// whyNoEvents says why the server's events couldn't be read, and whether
// trying again helps.
func whyNoEvents(err error) string {
	switch status.Code(err) {
	case codes.PermissionDenied:
		return "this token can't read the server's events; an admin token can"
	case codes.Unauthenticated:
		return "your session has expired; run `rune login`"
	case codes.Unimplemented:
		return "this server can't list its node's events"
	}
	return "its events can't be read now; try again in a few minutes"
}

// reportsOutcome reports whether the runed of release v records whether the
// host kept an upgrade to it. A build that doesn't say its version may.
func reportsOutcome(v string) bool {
	newer, err := upgrade.IsOlder(lastSilentRelease, v)
	return err != nil || newer
}

func confirmUpgradePlan(plan *upgradePlan, opts *upgradeOptions) error {
	doClient := !plan.clientAtTarget && !opts.serverOnly
	doServer := plan.doServer && !plan.serverAtTarget
	if doClient {
		warnDowngrade("client", version.Version, plan.target)
	}
	if doServer {
		warnDowngrade("server", plan.server.GetVersion(), plan.target)
		fmt.Println("Ingress and service-to-service traffic pause while the server restarts —")
		fmt.Println("typically seconds, up to half a minute while open connections finish, and a few")
		fmt.Println("minutes if the upgrade rolls back.")
		fmt.Println("Container instances keep running; process-mode services restart with it.")
		fmt.Println()
	}
	if opts.yes || (!doClient && !doServer) {
		return nil
	}
	what := "client"
	switch {
	case doServer && doClient:
		what = "server, then client"
	case doServer:
		what = "server"
	}
	if !confirmPrompt(fmt.Sprintf("Change %s to %s?", what, plan.target)) {
		return fmt.Errorf("aborted")
	}
	return nil
}

func warnDowngrade(what, from, target string) {
	// A version that can't be parsed is a build from source; the host decides.
	if older, err := upgrade.IsOlder(target, from); err == nil && older {
		fmt.Printf("⚠️  %s is OLDER than the %s's %s — this is a downgrade.\n", target, what, from)
	}
}

func executeUpgradePlan(ctx context.Context, hc *http.Client, api *client.Client, plan *upgradePlan, opts *upgradeOptions) error {
	skipped := ""
	switch {
	case plan.serverUnknown != nil:
		fmt.Printf("  server: answers as %s, but whether the host keeps it can't be told\n", plan.target)
	case plan.undecided:
		fmt.Printf("  server: answers as %s, but that isn't final yet; waiting\n", plan.target)
		if err := watchServerUpgrade(ctx, api, "", plan.target, plan.since); err != nil {
			return err
		}
	case plan.doServer && plan.serverAtTarget:
		fmt.Printf("  server: already at %s\n", plan.target)
	case plan.doServer:
		var err error
		if skipped, err = upgradeServer(ctx, api, plan.server, plan.checksums, plan.target); err != nil {
			return err
		}
		if skipped == "" {
			postRestartSweep(api)
			break
		}
		if opts.serverOnly {
			return errors.New(skipped)
		}
		fmt.Printf("  server: not upgraded — %s\n", skipped)
	}

	if !opts.serverOnly {
		if plan.clientAtTarget {
			fmt.Printf("  client: already at %s\n", plan.target)
		} else if err := upgradeClient(ctx, hc, plan.checksums, plan.target); err != nil {
			return err
		}
	}
	return plan.lastWord(skipped)
}

// lastWord ends the run once the CLI is done.
func (p *upgradePlan) lastWord(skipped string) error {
	var unknown cantTellError
	if errors.As(p.serverUnknown, &unknown) {
		// Not zero, so a script doesn't take the server as done.
		return fmt.Errorf("the CLI is on %s now. The server answers as %s too, but whether it stays on it can't be told (it may have just been upgraded): %s", p.target, p.target, unknown.why)
	}
	if skipped != "" {
		// Not a failure: nothing here is for this user to fix.
		fmt.Printf("The CLI is on %s now; the server is still on %s.\n", p.target, p.server.GetVersion())
		return nil
	}
	fmt.Printf("✓ now on %s\n", p.target)
	return nil
}

// probeServerVersion best-effort probes the configured context. Returns
// (nil, nil) when there is no reachable server; the caller degrades.
func probeServerVersion() (*generated.GetServerVersionResponse, *client.Client) {
	api, err := newAPIClient("", "")
	if err != nil {
		return nil, nil
	}
	hc := generated.NewHealthServiceClient(api.Conn())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := hc.GetServerVersion(ctx, &generated.GetServerVersionRequest{})
	if err != nil {
		_ = api.Close()
		return nil, nil
	}
	// These are printed, and the server may not be what we think it is.
	resp.Version = upgrade.SanitizeServerDetail(resp.GetVersion())
	resp.Os = upgrade.SanitizeServerDetail(resp.GetOs())
	resp.Arch = upgrade.SanitizeServerDetail(resp.GetArch())
	return resp, api
}

// upgradeServer stages the upgrade over the RPC and watches the host apply it.
// A non-empty skipped says why the server can't be upgraded by this user or
// where it runs, which doesn't stop the CLI from upgrading itself. Everything
// else is an error, so that the CLI never gets ahead of a server that somebody
// can still fix.
func upgradeServer(ctx context.Context, api *client.Client, server *generated.GetServerVersionResponse, checksums upgrade.Checksums, target string) (skipped string, err error) {
	if server.GetOs() != "linux" {
		return fmt.Sprintf("it runs on %s; servers upgrade themselves on linux only", server.GetOs()), nil
	}
	digest, err := checksums.Digest(upgrade.ServerAsset(server.GetArch()))
	if err != nil {
		return "", err
	}

	fmt.Printf("  server: staging %s ...\n", target)
	since, err := eventSeqBaseline(api)
	switch status.Code(err) {
	case codes.OK:
	case codes.PermissionDenied:
		return "this token can't read the server's events, which tell whether the host keeps an upgrade; an admin token can", nil
	case codes.Unimplemented, codes.Unauthenticated:
		return classifyStageError(err, target)
	default:
		return "", errors.New("the server's events can't be read now, so whether the host keeps an upgrade couldn't be told; nothing was staged. Try again in a few minutes")
	}
	ac := generated.NewAdminServiceClient(api.Conn())
	rctx, cancel := api.ContextWithTimeout(upgradeStageTimeout)
	defer cancel()
	_, err = ac.UpgradeServer(rctx, &generated.UpgradeServerRequest{
		Version: target,
		Sha256:  digest,
	})
	if err != nil {
		if skipped, err = classifyStageError(err, target); skipped != "" || err != nil {
			return skipped, err
		}
		fmt.Println("  server: connection dropped during staging — watching for the new version anyway")
	} else {
		fmt.Println("  server: staged (sha256 verified)")
	}
	fmt.Println("  server: applying — connection will drop while runed restarts")
	fmt.Println("          Ctrl-C is safe: the upgrade finishes or rolls back on the host")

	return "", watchServerUpgrade(ctx, api, server.GetVersion(), target, since)
}

// classifyStageError maps an UpgradeServer failure to what it means here; see
// upgradeServer. Neither a reason nor an error means that the reply may have
// been lost to the restart, so the upgrade may be under way.
func classifyStageError(err error, target string) (skipped string, hard error) {
	st, ok := status.FromError(err)
	if !ok {
		return "", nil
	}
	// The connection may not be authenticated, so this text could be anyone's:
	// no escapes reach the terminal, and it is marked as the server's.
	msg := upgrade.SanitizeServerDetail(st.Message())
	withCommand := func(why, command string) error {
		return fmt.Errorf("%s\n\n  %s\n\nThe CLI wasn't changed either. To upgrade only the CLI:  rune upgrade --client %s", why, command, target)
	}
	onHost := fmt.Sprintf("curl -fsSL https://raw.githubusercontent.com/%s/%s/scripts/upgrade-server.sh | sudo bash -s -- --version %s",
		upgrade.Repo, target, target)

	switch st.Code() {
	case codes.Unauthenticated:
		return "", errors.New("your session has expired — run `rune login`, then retry")
	case codes.PermissionDenied:
		return "you need an admin token", nil
	case codes.Unimplemented:
		return "", withCommand("this server is too old to upgrade itself. Run this on the host, once:", onHost)
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return "", nil
	case codes.FailedPrecondition:
	default:
		return "", fmt.Errorf("staging the upgrade failed. The server says: %q", msg)
	}
	switch upgrade.PreconditionReason(msg) {
	case upgrade.ReasonInProgress:
		return "", errors.New("another upgrade is in progress on the server; wait for it, then retry")
	case upgrade.ReasonNoSystemd:
		return "it isn't running under systemd, so it can't restart itself", nil
	case upgrade.ReasonUnitsMissing:
		return "", withCommand("the server's upgrade helper isn't set up, or not for its data directory. Run this on the host, once:", onHost)
	case upgrade.ReasonUnitsStopped:
		return "", withCommand("the server's upgrade helper is stopped. Run this on the host, then retry:", "sudo systemctl enable --now "+upgrade.UpgradePathUnit)
	case upgrade.ReasonNeedsPermit:
		return "", withCommand("root must allow a downgrade on the host. Run this there, then retry within an hour. It works once, for this version:", upgrade.PermitCommand(target))
	default:
		return "", fmt.Errorf("the host isn't ready for the upgrade. The server says: %q", msg)
	}
}

// eventSeqBaseline records the newest event's sequence and timestamp before
// staging, so the watch can tell this attempt's outcome from a previous one
// without comparing a server timestamp to the local clock.
func eventSeqBaseline(api *client.Client) (eventBaseline, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := generated.NewEventServiceClient(api.Conn()).ListEvents(ctx, &generated.ListEventsRequest{Limit: 1})
	if err != nil {
		return eventBaseline{}, err
	}
	if newest := resp.GetEvents(); len(newest) > 0 {
		return baselineOf(newest[0]), nil
	}
	return eventBaseline{}, nil
}

func baselineOf(e *generated.Event) eventBaseline {
	return eventBaseline{seq: e.GetSeq(), lastSeen: e.GetLastSeen()}
}

// justBefore is the baseline of an upgrade that is joined: its staging counts,
// and tells its outcome from an older attempt's. Without a number, the second
// before the staging was last seen.
func justBefore(staged *generated.Event) (eventBaseline, bool) {
	if staged.GetSeq() > 0 {
		return eventBaseline{seq: staged.GetSeq() - 1}, true
	}
	t, err := time.Parse(time.RFC3339, staged.GetLastSeen())
	if err != nil {
		return eventBaseline{}, false
	}
	return eventBaseline{lastSeen: t.Add(-time.Second).UTC().Format(time.RFC3339)}, true
}

// nodeEvents returns the events of the server's node, newest first, where
// upgrades are recorded. The server keeps the newest 50 of a resource, which
// cover more than a watch.
func nodeEvents(api *client.Client) ([]*generated.Event, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// On a single node, "local" names whichever node it is.
	d, err := generated.NewDescribeServiceClient(api.Conn()).Describe(ctx, &generated.DescribeRequest{Kind: "node", Name: "local"})
	if err != nil {
		return nil, err
	}
	id := ""
	for _, kv := range d.GetResult().GetIdentity() {
		if kv.GetKey() == "ID" {
			id = kv.GetValue()
		}
	}
	if id == "" {
		return nil, status.Error(codes.Unimplemented, "the server doesn't name its node")
	}
	resp, err := generated.NewEventServiceClient(api.Conn()).ListEvents(ctx, &generated.ListEventsRequest{For: "node/" + id, Limit: 50})
	if err != nil {
		return nil, err
	}
	return resp.GetEvents(), nil
}

// unfinishedUpgrade returns the event of the last upgrade that was staged, if no
// outcome followed it. An old one is most likely over, and its outcome was lost.
func unfinishedUpgrade(events []*generated.Event) (*generated.Event, time.Duration) {
	var staged *generated.Event
	for _, e := range events {
		if e.GetReason() == "UpgradeStaged" && (staged == nil || e.GetLastSeen() > staged.GetLastSeen()) {
			staged = e
		}
	}
	if staged == nil {
		return nil, 0
	}
	for _, e := range events {
		if isUpgradeOutcome(e) && baselineOf(staged).newerThan(e.GetSeq(), e.GetLastSeen()) {
			return nil, 0
		}
	}
	at, err := time.Parse(time.RFC3339, staged.GetLastSeen())
	if err != nil {
		return nil, 0
	}
	return staged, time.Since(at)
}

func isUpgradeOutcome(e *generated.Event) bool {
	switch e.GetReason() {
	case eventApplied, eventApplied + "WithNote", "UpgradeRolledBack", "UpgradeFailed", "UpgradeSkipped":
		return true
	}
	return false
}

// eventBaseline is the newest event before staging, by number, or by when it
// was last seen for a server that doesn't number its events. A repeat of an
// event gets a new number.
type eventBaseline struct {
	seq      int64
	lastSeen string
}

// newerThan reports whether an event is from this attempt.
func (b eventBaseline) newerThan(seq int64, lastSeen string) bool {
	if seq > b.seq {
		return true
	}
	return b.lastSeen != "" && lastSeen > b.lastSeen
}

// watchServerUpgrade waits until the host has decided about the upgrade. That
// is not yet when the new version answers: a crash-looping one does too, for a
// few seconds each time, and the host then goes back to the old one.
func watchServerUpgrade(ctx context.Context, api *client.Client, fromVersion, target string, since eventBaseline) error {
	w := serverWatch{api: api, from: fromVersion, target: target, since: since}
	began := time.Now()
	deadline := began.Add(upgradeWatchDeadline)
	for poll := 1; time.Now().Before(deadline); poll++ {
		if done, err := w.poll(ctx, poll%5 == 0); done {
			return err
		}
		if w.starting() {
			deadline = laterOf(deadline, time.Now().Add(upgradeStartingGrace), began.Add(upgradeWatchLimit))
		}
		if poll%15 == 0 {
			w.progress()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(watchInterval):
		}
	}
	return w.diagnosis(readAttempt(api, since, target).outcome)
}

const watchInterval = 2 * time.Second

// serverWatch is what the CLI has seen of the server during an upgrade.
type serverWatch struct {
	api          *client.Client
	from, target string
	since        eventBaseline

	version string // what the server answered just now, "" if it didn't
	ready   bool
	// downSince is when it first stopped answering, silentSince when it last did
	// if it still doesn't answer, and downFor how long it was silent in all.
	downSince, silentSince time.Time
	downFor                time.Duration
	cameUp                 bool // the new version has been ready
	// goodSince is since when the new version has answered without a break.
	goodSince time.Time
	// restarted: the old version answered as still starting, so runed has
	// restarted since the staging began. unstaged counts looks since then that
	// found the old version ready and nothing staged.
	restarted bool
	unstaged  int
	// dropped: it stopped answering, and the old version answered after. A
	// restart may fit between two looks, but so does a dropped connection, so
	// this only makes the CLI read the server's record of the attempt.
	dropped bool
}

// poll asks the server once, and reports whether the outcome is known. While
// the old version answers, it only looks for events if told to.
func (w *serverWatch) poll(ctx context.Context, checkEvents bool) (done bool, err error) {
	// After a minute down, gRPC would wait up to two between attempts.
	w.api.Conn().ResetConnectBackoff()
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := generated.NewHealthServiceClient(w.api.Conn()).GetServerVersion(pctx, &generated.GetServerVersionRequest{})
	if err != nil {
		w.silent()
		return false, nil
	}
	good := w.answered(resp)
	back := w.restarted && w.version == w.from && w.ready
	var a attempt
	if good || checkEvents || back || (w.dropped && w.version == w.from) {
		a = readAttempt(w.api, w.since, w.target)
	}
	event := a.outcome
	applied := strings.HasPrefix(event, eventApplied)
	if good && applied {
		printWatchSuccess(w.target, w.downFor, event)
		return true, nil
	}
	if good && event == "" {
		if done, err := w.settled(a); done {
			return done, err
		}
	}
	if event != "" && !applied {
		return true, w.diagnosis(event)
	}
	return w.notStaged(back, a)
}

// silent notes a look at which the server didn't answer.
func (w *serverWatch) silent() {
	w.version, w.goodSince = "", time.Time{}
	if w.downSince.IsZero() {
		w.downSince = time.Now()
	}
	if w.silentSince.IsZero() {
		w.silentSince = time.Now()
	}
}

// answered notes an answer, and reports whether it is the new version, ready.
func (w *serverWatch) answered(resp *generated.GetServerVersionResponse) bool {
	if !w.silentSince.IsZero() {
		w.downFor += time.Since(w.silentSince)
		w.silentSince = time.Time{}
	}
	w.version, w.ready = upgrade.SanitizeServerDetail(resp.GetVersion()), resp.Ready == nil || resp.GetReady()
	if w.version == w.from && !w.ready {
		w.restarted = true
	}
	if w.version == w.from && !w.downSince.IsZero() {
		w.dropped = true
	}
	good := w.version == w.target && w.ready
	if !good {
		w.goodSince = time.Time{}
	} else if w.goodSince.IsZero() {
		w.sawTarget()
	}
	return good
}

// notStaged ends the watch once the old version, back after a restart, has
// nothing staged: a restart while staging leaves nothing to apply, and no
// outcome will come.
func (w *serverWatch) notStaged(back bool, a attempt) (bool, error) {
	if !back || !a.listed || a.staged {
		w.unstaged = 0
		return false, nil
	}
	if w.unstaged++; w.unstaged < 3 {
		return false, nil
	}
	return true, fmt.Errorf("the server restarted before it had staged %s, so nothing changed. Retry:  rune upgrade %s", w.target, w.target)
}

func (w *serverWatch) progress() {
	switch {
	case w.version == "" && !w.downSince.IsZero():
		fmt.Printf("  server: down (it first stopped answering %s ago)\n", time.Since(w.downSince).Round(time.Second))
	case w.starting():
		fmt.Printf("  server: %s answers and is still starting, for instance mounting volumes; the host waits up to %d minutes\n",
			w.target, int(upgrade.StartingBudget.Minutes()))
	}
}

// starting: the new version answers, but isn't ready yet.
func (w *serverWatch) starting() bool { return w.version == w.target && !w.ready }

// laterOf returns the later of a and b, but nothing after limit.
func laterOf(a, b, limit time.Time) time.Time {
	if b.After(a) {
		a = b
	}
	if a.After(limit) {
		return limit
	}
	return a
}

func (w *serverWatch) sawTarget() {
	w.goodSince = time.Now()
	if w.cameUp {
		return
	}
	w.cameUp = true
	fmt.Printf("  server: %s is running; the host watches it for %s before it keeps it\n", w.target, humanMinutes(upgrade.HoldDown))
}

func (w *serverWatch) diagnosis(event string) error {
	if w.from == "" && w.version != w.target {
		w.from = w.version // joined late, when the new version answered already
	}
	return watchTimeoutDiagnosis(upgradeContextName(), w.from, w.target, w.version, w.ready, event)
}

// upgradeSettled is how long the new version must answer without a break when
// no decision of the host's will come. It is longer than the host can take to
// decide: its minute starts when it sees ready itself, a bad look extends it,
// and installing the new applier and reporting the result follow.
const upgradeSettled = 3 * time.Minute

// lastSilentRelease is the last release whose runed doesn't record upgrades.
const lastSilentRelease = "v0.0.1-dev.153"

// settled decides about a new version that answers well but has no outcome
// yet. The host may still roll it back after a restart too short for the CLI
// to see, so only a target that can't report its outcome counts as kept by
// staying up. A build that doesn't say its version is waited for.
func (w *serverWatch) settled(a attempt) (bool, error) {
	reports := reportsOutcome(w.target)
	switch {
	case a.listed && a.staged && reports, time.Since(w.goodSince) <= upgradeSettled:
		return false, nil
	case !a.listed:
		return true, fmt.Errorf("the server runs %s and has answered for %s, but its events can't be read, so whether the host keeps it isn't known — on %s check: journalctl -u runed-upgrade -n 30",
			w.target, time.Since(w.goodSince).Round(time.Second), upgradeContextName())
	}
	fmt.Printf("  server: the host doesn't report its decision for %s; it has stayed up for %s\n", w.target, upgradeSettled)
	printWatchSuccess(w.target, w.downFor, "")
	return true, nil
}

func humanMinutes(d time.Duration) string {
	if d == time.Minute {
		return "a minute"
	}
	return d.String()
}

// eventApplied starts the reason of every event for an upgrade that was kept.
const eventApplied = "UpgradeApplied"

func printWatchSuccess(target string, downFor time.Duration, event string) {
	down := ""
	if downFor > 0 {
		down = fmt.Sprintf(" (its API was down %ds)", int(downFor.Seconds()))
	}
	fmt.Printf("  server: %s is running and healthy%s\n", target, down)
	// The host kept the new version but left something for the operator to do.
	if strings.HasPrefix(event, eventApplied+"WithNote") {
		fmt.Printf("  note: the server says: %q\n", event)
	}
}

// watchTimeoutDiagnosis is the pure decision; terminalEvent is the most
// recent APPLY-outcome event ("" when none). UpgradeStaged is deliberately
// not a terminal event — the stager emits it before creating the trigger,
// so it exists on every attempt and would make "never applied"
// undetectable.
func watchTimeoutDiagnosis(host, fromVersion, target, lastVersion string, lastReady bool, terminalEvent string) error {
	switch {
	case lastVersion == target && terminalEvent != "":
		return fmt.Errorf("the host gave up on %s — see: journalctl -u runed-upgrade on %s\n(%s)", target, host, terminalEvent)
	case lastVersion == target && lastReady:
		return fmt.Errorf("the server runs %s, but the host hasn't recorded whether it keeps it — on %s check: journalctl -u runed-upgrade -n 30", target, host)
	case lastVersion == target && !lastReady:
		return fmt.Errorf("the server runs %s but hasn't finished starting, and the host hasn't decided about it — on %s check: journalctl -u runed -u runed-upgrade -n 80", target, host)
	case lastVersion == fromVersion && strings.HasPrefix(terminalEvent, "UpgradeNotStaged"):
		return fmt.Errorf("the server didn't stage %s, so nothing changed. Retry:  rune upgrade %s\n(%s)", target, target, terminalEvent)
	case lastVersion == fromVersion && strings.Contains(terminalEvent, "rolled-back"):
		return fmt.Errorf("server rolled back to %s; what services wrote meanwhile is kept — see: journalctl -u runed-upgrade on %s\n(%s)", fromVersion, host, terminalEvent)
	case lastVersion == fromVersion && terminalEvent == "":
		return fmt.Errorf("server still reports %s and no apply outcome was recorded — on %s check: journalctl -u runed-upgrade -n 80, then systemctl status runed-upgrade.path", fromVersion, host)
	case lastVersion == fromVersion:
		return fmt.Errorf("server still reports %s (%s) — see journalctl -u runed-upgrade on %s", fromVersion, terminalEvent, host)
	case terminalEvent != "":
		return fmt.Errorf("the host didn't apply %s, and the server now reports %q — see journalctl -u runed-upgrade on %s\n(%s)", target, lastVersion, host, terminalEvent)
	default:
		return fmt.Errorf("the server isn't answering as expected, and it's taking too long — on %s check: systemctl status runed, then journalctl -u runed -u runed-upgrade -n 80", host)
	}
}

// attempt is what the server's events say about this upgrade.
type attempt struct {
	listed  bool   // the events could be read
	staged  bool   // this attempt's UpgradeStaged is among them
	outcome string // its outcome, "" if none yet
}

// readAttempt finds this attempt's outcome. It counts only after this
// attempt's UpgradeStaged, and only if it names this target or no version:
// a runed that restarts reports the last result it saw, which may be another
// attempt's. Everything since the baseline is read, because a restart is the
// noisiest moment on the box and would push the staging out of a short list.
func readAttempt(api *client.Client, since eventBaseline, target string) attempt {
	events, ok := eventsSince(api, since)
	if !ok {
		return attempt{}
	}
	a := attempt{listed: true}
	var staged eventBaseline
	for _, e := range events {
		if e.GetReason() == "UpgradeStaged" && since.newerThan(e.GetSeq(), e.GetLastSeen()) &&
			strings.Contains(e.GetMessage(), " to "+target+" staged") {
			a.staged, staged = true, baselineOf(e)
			break
		}
	}
	// In whatever order the server lists them: the newest that counts.
	var best *generated.Event
	for _, e := range events {
		if !since.newerThan(e.GetSeq(), e.GetLastSeen()) || !a.counts(e, staged, target) {
			continue
		}
		if best == nil || baselineOf(best).newerThan(e.GetSeq(), e.GetLastSeen()) {
			best = e
		}
	}
	if best != nil {
		a.outcome = upgrade.SanitizeServerDetail(best.GetReason() + ": " + best.GetMessage())
	}
	return a
}

// counts reports whether e is this attempt's outcome.
func (a attempt) counts(e *generated.Event, staged eventBaseline, target string) bool {
	if e.GetReason() == "UpgradeNotStaged" {
		// For this target, and not another request's "already in progress",
		// which may be this one.
		return !a.staged && strings.Contains(e.GetMessage(), " to "+target+" wasn't staged") &&
			upgrade.PreconditionReason(e.GetMessage()) != upgrade.ReasonInProgress
	}
	return isUpgradeOutcome(e) && a.staged && staged.newerThan(e.GetSeq(), e.GetLastSeen()) && namesTarget(e.GetMessage(), target)
}

// eventsSince reads the events after the baseline, a few pages at most. A
// server that doesn't know AfterSeq answers with its newest ones instead.
func eventsSince(api *client.Client, since eventBaseline) ([]*generated.Event, bool) {
	var out []*generated.Event
	after := since.seq
	for range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		resp, err := generated.NewEventServiceClient(api.Conn()).ListEvents(ctx, &generated.ListEventsRequest{Limit: 1000, AfterSeq: &after})
		cancel()
		if err != nil {
			return nil, false
		}
		out = append(out, resp.GetEvents()...)
		if resp.LastSeq == nil || resp.GetLastSeq() <= after || len(resp.GetEvents()) == 0 {
			break
		}
		after = resp.GetLastSeq()
	}
	return out, true
}

// namesTarget: an outcome's message names "from -> to" once the applier knew
// the version.
func namesTarget(msg, target string) bool {
	_, to, ok := strings.Cut(msg, " -> ")
	return !ok || to == target || strings.HasPrefix(to, target+" ")
}

// postRestartSweep names the services that did not come back after the
// restart and prints the exact command to re-arm each. A runed restart can
// leave a volume-backed service stranded (VolumeNotReady) where it needs a
// deliberate `rune restart` rather than patience.
//
// It reads Service, not Instance: only Service carries status_reason, the
// machine-friendly slug. Instance has status_message (prose) but no slug to
// match on.
func postRestartSweep(api *client.Client) {
	failed := failedServices(api)
	if len(failed) > 0 {
		fmt.Println("  waiting for services to come back ...")
	}
	// Most come back by themselves: a start that the restart cut short is retried.
	for wait := time.Minute; len(failed) > 0 && wait > 0; wait -= 5 * time.Second {
		time.Sleep(5 * time.Second)
		failed = failedServices(api)
	}
	for _, svc := range failed {
		why := svc.GetStatusReason()
		if why == "" {
			why = svc.GetStatus().String()
		}
		ns, name := upgrade.SanitizeServerDetail(svc.GetNamespace()), upgrade.SanitizeServerDetail(svc.GetName())
		fmt.Printf("  note: %s/%s is not running (%s) — if it doesn't come back: rune restart %s -n %s\n",
			ns, name, upgrade.SanitizeServerDetail(why), name, ns)
	}
}

// failedServices leaves out the pending ones: seconds after the restart they are
// converging, not stranded. A stalled instance makes its service fail.
func failedServices(api *client.Client) (failed []*generated.Service) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := generated.NewServiceServiceClient(api.Conn()).ListServices(ctx, &generated.ListServicesRequest{Namespace: "*"})
	if err != nil {
		return nil
	}
	for _, svc := range resp.GetServices() {
		if svc.GetStatus() == generated.ServiceStatus_SERVICE_STATUS_FAILED {
			failed = append(failed, svc)
		}
	}
	return failed
}

func upgradeClient(ctx context.Context, hc *http.Client, checksums upgrade.Checksums, target string) error {
	digest, err := checksums.Digest(upgrade.CLIAsset(runtime.GOOS, runtime.GOARCH))
	if err != nil {
		return err
	}
	// On the server's own host, that upgrade has already replaced this file.
	if path, err := upgrade.OwnPath(); err == nil {
		if v, _ := upgrade.InstalledVersion(path); v == target {
			fmt.Printf("  client: %s is already %s\n", path, target)
			return nil
		}
	}
	path, err := upgrade.SelfUpdate(ctx, hc, target, digest)
	var notWritable *upgrade.ErrBinaryNotWritable
	if errors.As(err, &notWritable) {
		return fmt.Errorf("cannot replace %s (installed by root?) — run:  sudo %s upgrade --client %s", path, path, target)
	}
	if err != nil {
		return err
	}
	fmt.Printf("  client: %s → %s (sha256 verified)\n", path, target)
	return nil
}

var (
	stdinScanner     *bufio.Scanner
	stdinScannerOnce sync.Once
)

func confirmPrompt(q string) bool {
	fmt.Printf("%s [y/N] ", q)
	stdinScannerOnce.Do(func() { stdinScanner = bufio.NewScanner(os.Stdin) })
	if !stdinScanner.Scan() {
		fmt.Println("\nnot a terminal — re-run with --yes to confirm non-interactively")
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(stdinScanner.Text()))
	return answer == "y" || answer == "yes"
}

func upgradeContextName() string {
	if n := viper.GetString("current-context"); n != "" {
		return n
	}
	return "default"
}

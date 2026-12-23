package startup

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/upgrade"
)

// newUpgradeStager builds the upgrade stager. Constructed unconditionally
// on linux — whether this deployment can actually self-upgrade (applier
// units installed, path unit watching this data dir) is checked per
// staging call, so a dev shell answers with a precise FailedPrecondition
// rather than being silently un-wired.
func newUpgradeStager(dataDir, nodeID string, eventLog events.EventLog, logger log.Logger) *upgrade.Stager {
	if runtime.GOOS != "linux" {
		return nil
	}
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs // as the path unit names it
	}
	return &upgrade.Stager{
		DataDir:  dataDir,
		NodeID:   nodeID,
		EventLog: eventLog,
		Logger:   logger.WithComponent("upgrade-stager"),
	}
}

// upgradeEvent maps an applier result to the event that reports it.
//
// A successful apply that still carries a reason left something for the
// operator to do, so it gets a reason of its own.
func upgradeEvent(res *upgrade.Result) (types.EventLevel, string, string) {
	level, reason := types.EventLevelInfo, "UpgradeApplied"
	switch res.Outcome {
	case "success":
		if res.Reason != "" {
			reason = "UpgradeAppliedWithNote"
		}
	case "rolled-back":
		level, reason = types.EventLevelWarn, "UpgradeRolledBack"
	case "failed":
		level, reason = types.EventLevelWarn, "UpgradeFailed"
	case "noop":
		reason = "UpgradeSkipped"
	}
	msg := "Server upgrade " + res.Outcome
	if res.ToVersion != "" {
		msg += ": " + res.FromVersion + " -> " + res.ToVersion
	}
	if res.Reason != "" {
		msg += " (" + res.Reason + ")"
	}
	return level, reason, msg
}

// watchUpgradeResult polls for the applier's result file and emits the
// matching event within seconds. The applier cannot emit events itself
// (it is a separate root process, and for a failed-before-restart apply
// runed never restarts), and emitting only at next startup would sit on a
// failure until some unrelated restart weeks later surfaces a stale alarm.
//
// The file lives in a directory only root can write to, which is what makes it
// unforgeable by this (unprivileged) process's own account; ownership is
// re-checked before trusting the content.
func watchUpgradeResult(ctx context.Context, eventLog events.EventLog, nodeID, reported string, logger log.Logger) {
	lastSeen, first := readReported(reported), true

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		res, fi, err := upgrade.ReadResult()
		if err != nil {
			continue
		}
		if !upgrade.ResultOwnedByRoot(fi) {
			continue
		}
		mtime := fi.ModTime()
		if !mtime.After(lastSeen) {
			continue
		}
		// On the first observation (typically right after the restart an
		// apply just performed) only a recent result is news; an old one was
		// reported already, by a runed that didn't note which it reported.
		if first && time.Since(mtime) > 10*time.Minute {
			lastSeen = mtime
			first = false
			continue
		}
		first = false
		lastSeen = mtime

		level, reason, msg := upgradeEvent(res)
		now := time.Now().UTC()
		if err := eventLog.Emit(ctx, types.Event{
			Kind: "Node", Name: nodeID, Level: level, Reason: reason, Message: msg,
			FirstSeen: now, LastSeen: now, Count: 1,
		}); err != nil {
			logger.Warn("Failed to emit upgrade result event", log.Err(err))
		} else if err := writeReported(reported, mtime); err != nil {
			logger.Warn("Failed to note the upgrade result as reported; a restart may report it again", log.Err(err))
		}
		logger.Info("Upgrade result observed", log.Str("outcome", res.Outcome), log.Str("to", res.ToVersion))
	}
}

// reportedPath holds the time of the last result reported, so that a restart
// doesn't report it again.
func reportedPath(dataDir string) string { return filepath.Join(dataDir, "upgrade-reported") }

func readReported(path string) time.Time {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func writeReported(path string, t time.Time) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(t.UnixNano(), 10)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

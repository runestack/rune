package upgrade

import "time"

// Where things are on a host. Variables only so that tests can use a temporary
// directory, as an ordinary user.
var (
	// ApplierPath is root's own copy of runed, which the units start.
	ApplierPath = "/usr/local/lib/rune/apply-upgrade"

	// resultDir holds the applier's result. The service user can read it but
	// not write to it, so the result can't be forged.
	resultDir = "/run/runed-upgrade"

	// stateDir is the applier's own: its record of an unfinished upgrade, the
	// backups, and the files it is working on. Not under the data dir, which
	// belongs to the service user, nor in /run, which is too small on a host
	// with little memory.
	stateDir = "/var/lib/rune-upgrade"

	// permitPath is the file with which root allows one downgrade, to exactly
	// the version it holds.
	permitPath = "/etc/rune/allow-downgrade"

	unitDir = "/etc/systemd/system"

	// The owner checkRootOwned wants, and the directory it starts from.
	trustedUID  uint32
	trustedBase = "/"
)

// StartingBudget is how long the host waits for a new server that already
// answers but isn't ready. One that doesn't answer gets much less.
const StartingBudget = 15 * time.Minute

// HoldDown is how long the host watches a new version after it first answers
// ready, before it keeps it. A crash later than that isn't rolled back.
const HoldDown = time.Minute

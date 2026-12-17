package upgrade

// Where things are on a host. Variables only so that tests can use a temporary
// directory, as an ordinary user.
var (
	// ApplierPath is root's own copy of runed, which the units start.
	ApplierPath = "/usr/local/lib/rune/apply-upgrade"

	// workdir is the applier's scratch space and holds its result. The service
	// user can read it but not write to it, so the result can't be forged. It
	// is in memory: files are deleted as soon as they aren't needed.
	workdir = "/run/runed-upgrade"

	// permitPath is the file with which root allows one downgrade, to exactly
	// the version it holds.
	permitPath = "/etc/rune/allow-downgrade"

	unitDir = "/etc/systemd/system"

	// The owner checkRootOwned wants, and the directory it starts from.
	trustedUID  uint32
	trustedBase = "/"
)

package systemd

import (
	"fmt"
	"regexp"
	"strings"
)

// UpgradeUnitOptions parameterizes the units behind `rune upgrade`.
type UpgradeUnitOptions struct {
	// StagingDir is <data-dir>/upgrade, where runed stages an upgrade.
	StagingDir string
	// ApplierPath is root's own copy of runed. The units never start the
	// installed runed: it may be a release that takes `apply-upgrade` for a
	// stray argument and starts a second server, as root.
	ApplierPath string
	// PendingPath is the applier's record of an upgrade it hasn't finished.
	PendingPath string
	// WorkDir exists only while the applier runs, or if it was killed.
	WorkDir string
}

// unitSafePath is what fits in a unit file without quoting or escaping.
var unitSafePath = regexp.MustCompile(`^/[A-Za-z0-9._/@:+-]*$`)

// RenderUpgradeUnits returns the units by file name:
//
//   - runed-upgrade.path starts the service when an upgrade is staged
//   - runed-upgrade.service applies it
//   - runed-upgrade-resume.service finishes or undoes one that was cut short,
//     at boot or right after the applier died
func RenderUpgradeUnits(o UpgradeUnitOptions) (map[string]string, error) {
	for _, p := range []string{o.StagingDir, o.ApplierPath, o.PendingPath, o.WorkDir} {
		if !unitSafePath.MatchString(p) {
			return nil, fmt.Errorf("systemd: %q can't be used in an upgrade unit", p)
		}
	}
	r := strings.NewReplacer("{{staging}}", o.StagingDir, "{{applier}}", o.ApplierPath, "{{pending}}", o.PendingPath, "{{work}}", o.WorkDir)
	return map[string]string{
		"runed-upgrade.path":           r.Replace(upgradePathTemplate),
		"runed-upgrade.service":        r.Replace(upgradeServiceTemplate),
		"runed-upgrade-resume.service": r.Replace(upgradeResumeTemplate),
	}, nil
}

// The applier removes `ready` first thing, so a finished upgrade, good or bad,
// can't start the service again.
const upgradePathTemplate = `[Unit]
Description=Watch for a staged Rune server upgrade

[Path]
PathExists={{staging}}/ready
Unit=runed-upgrade.service

[Install]
WantedBy=multi-user.target
`

const upgradeServiceTemplate = `[Unit]
Description=Rune server upgrade
After=network-online.target
Wants=network-online.target
ConditionPathExists={{staging}}/ready
OnFailure=runed-upgrade-resume.service

[Service]
Type=oneshot
# A fresh release can take minutes to reach every download server, and a timeout
# would cut the upgrade short.
TimeoutStartSec=infinity
ExecStart={{applier}} --staging {{staging}}
`

// After runed.service, which is what it checks. Not Before: it restarts runed,
// and would wait for itself.
const upgradeResumeTemplate = `[Unit]
Description=Finish or undo an interrupted Rune server upgrade
After=runed.service
# Either of the two.
ConditionPathExists=|{{pending}}
ConditionPathExists=|{{work}}

[Service]
Type=oneshot
TimeoutStartSec=infinity
ExecStart={{applier}} --staging {{staging}} --resume

[Install]
WantedBy=multi-user.target
`

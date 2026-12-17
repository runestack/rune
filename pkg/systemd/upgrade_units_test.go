package systemd

import (
	"strings"
	"testing"
)

func TestRenderUpgradeUnits(t *testing.T) {
	o := UpgradeUnitOptions{
		StagingDir:  "/srv/rune/upgrade",
		ApplierPath: "/usr/local/lib/rune/apply-upgrade",
		PendingPath: "/var/lib/rune-upgrade/pending.json",
		WorkDir:     "/var/lib/rune-upgrade/work",
	}
	units, err := RenderUpgradeUnits(o)
	if err != nil {
		t.Fatal(err)
	}
	for unit, wants := range map[string][]string{
		"runed-upgrade.path": {
			"PathExists=/srv/rune/upgrade/ready", "Unit=runed-upgrade.service", "WantedBy=multi-user.target",
		},
		"runed-upgrade.service": {
			"ConditionPathExists=/srv/rune/upgrade/ready", "OnFailure=runed-upgrade-resume.service",
			"TimeoutStartSec=infinity", "ExecStart=/usr/local/lib/rune/apply-upgrade --staging /srv/rune/upgrade\n",
		},
		"runed-upgrade-resume.service": {
			"ConditionPathExists=|/var/lib/rune-upgrade/pending.json\nConditionPathExists=|/var/lib/rune-upgrade/work\n", "WantedBy=multi-user.target", "After=runed.service",
			"ExecStart=/usr/local/lib/rune/apply-upgrade --staging /srv/rune/upgrade --resume\n",
		},
	} {
		for _, want := range wants {
			if !strings.Contains(units[unit], want) {
				t.Errorf("%s lacks %q:\n%s", unit, want, units[unit])
			}
		}
		if strings.Contains(units[unit], "{{") || strings.Contains(units[unit], "/usr/local/bin/runed") {
			t.Errorf("%s has an unfilled field, or starts the installed runed:\n%s", unit, units[unit])
		}
	}

	for _, bad := range []string{"", "relative/dir", "/with space", "/with\nnewline", "/with%h", "/with$HOME", "/with\"quote"} {
		o := o
		o.StagingDir = bad
		if _, err := RenderUpgradeUnits(o); err == nil {
			t.Errorf("staging dir %q should be refused", bad)
		}
	}
}

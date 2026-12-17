//go:build linux

package upgrade

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConsume_ErrorStillConsumesReady pins the no-refire contract: a
// consume that fails (here: ready exists but the manifest is missing)
// must still remove `ready`, or systemd refires the oneshot in a loop
// until the path unit trips into failed state and the feature is wedged.
func TestConsume_ErrorStillConsumesReady(t *testing.T) {
	staging := t.TempDir()
	if err := os.WriteFile(filepath.Join(staging, readyName), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := NewApplier(staging)
	a.serviceUID = func() (uint32, error) { return uint32(os.Getuid()), nil }
	if _, _, err := a.consume(); err == nil {
		t.Fatal("consume with no manifest must error")
	}
	if _, err := os.Stat(filepath.Join(staging, readyName)); !os.IsNotExist(err) {
		t.Fatal("a failed consume must still remove the ready trigger")
	}
}

// The staged version is interpolated into the release URL this applier
// fetches its checksums from — the anchor for every byte it installs. A
// version that is not a semver tag could point that fetch somewhere else,
// so parseManifest refuses it before it can reach DownloadURL.
func TestParseManifest_RejectsNonSemverVersion(t *testing.T) {
	for _, bad := range []string{
		`{"version":"../../../attacker/evil/releases/download/v1"}`,
		`{"version":"v1 v2"}`,
		`{"version":"not-a-version"}`,
		`{"version":""}`,
	} {
		if _, err := parseManifest([]byte(bad)); err == nil {
			t.Fatalf("manifest %s must be refused", bad)
		}
	}
	m, err := parseManifest([]byte(`{"version":"v0.0.1-dev.150"}`))
	if err != nil || m.Version != "v0.0.1-dev.150" {
		t.Fatalf("a real tag must parse: %v %v", m, err)
	}
}

// An upgrade may only rewrite a unit that nobody has changed.
func TestRefreshRunedUnit(t *testing.T) {
	const old = "# old comment\n[Service]\nUser=rune\nLimitNOFILE=65536\n"
	const now = "# new comment\n[Service]\nUser=rune\nLimitNOFILE=65536\nAmbientCapabilities=CAP_NET_ADMIN\n"
	for _, c := range []struct {
		name, unit, old, now string
		err                  error
		want                 string // the unit afterwards
		note                 bool
	}{
		{"as the old release wrote it", old, old, now, nil, now, false},
		{"with other comments, as the installer writes it", "[Service]\nUser=rune\n\nLimitNOFILE=65536\n", old, now, nil, now, false},
		{"another value", strings.Replace(old, "65536", "1048576", 1), old, now, nil, strings.Replace(old, "65536", "1048576", 1), true},
		{"one more setting", old + "EnvironmentFile=/etc/rune/env\n", old, now, nil, old + "EnvironmentFile=/etc/rune/env\n", true},
		{"one more setting, but the template didn't change", old + "Nice=1\n", old, "#\n" + old, nil, old + "Nice=1\n", false},
		{"already has what is new", "#\n" + now, old, now, nil, "#\n" + now, false},
		{"template unknown", old, "", now, errors.New("no template"), old, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t)
			h.write(t, "units/"+runedUnit, c.unit)
			note := refreshRunedUnit(c.old, c.now, c.err)
			if (note != "") != c.note {
				t.Errorf("note %q", note)
			}
			if b, _ := os.ReadFile(h.path("units/" + runedUnit)); string(b) != c.want {
				t.Errorf("the unit is now:\n%s", b)
			}
		})
	}
}

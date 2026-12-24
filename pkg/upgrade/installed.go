package upgrade

import (
	"bytes"
	"debug/buildinfo"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// applierMarker tells a release that can apply upgrades from one that can't,
// without running it: arming the upgrade units for a release that doesn't know
// them would leave `rune upgrade` staging upgrades that nothing applies.
//
// It must never change. The shell installers search for the same bytes.
//
// A variable, not a constant: on amd64 the compiler would spread a constant over
// several instructions, and nothing could find it.
var applierMarker = []byte("rune-upgrade-applier-9f1c7a52e0d84b6fa3b1c85e27d6409b")

// HasApplier reports whether the runed binary at path can apply upgrades.
func HasApplier(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	// In pieces: runed is 100 MB, and the host may be small. Each piece starts
	// with the end of the one before, in case the marker spans the two.
	buf := make([]byte, 1<<20)
	kept := 0
	for {
		n, err := io.ReadFull(f, buf[kept:])
		if bytes.Contains(buf[:kept+n], applierMarker) {
			return true, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		kept = copy(buf, buf[len(buf)-len(applierMarker):])
	}
}

// versionFlag is how the release build stamps pkg/version.
const versionFlag = "github.com/runestack/rune/pkg/version.Version="

// InstalledVersion reads a binary's version from the build settings Go records
// in it, without running it.
func InstalledVersion(path string) (string, error) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the version of %s: %w", path, err)
	}
	for _, s := range bi.Settings {
		if s.Key != "-ldflags" {
			continue
		}
		for _, f := range strings.Fields(s.Value) {
			if v, ok := strings.CutPrefix(strings.Trim(f, `"'`), versionFlag); ok && v != "" {
				return v, nil
			}
		}
	}
	return "", fmt.Errorf("%s doesn't record a version", path)
}

// needsPermit reports whether going from installed to target takes a permit:
// for an older version, and whenever the two can't be compared.
func needsPermit(target, installed string) bool {
	older, err := IsOlder(target, installed)
	return err != nil || older
}

func alreadyInstalled(v string) string {
	return v + " is already installed; if the server still reports another version, restart it:  sudo systemctl restart runed"
}

// whyPermit says why this upgrade takes a permit.
func whyPermit(target, installed string) string {
	if _, err := IsOlder(target, installed); err != nil {
		return fmt.Sprintf("the installed build doesn't say which version it is, so %s may be older", target)
	}
	return fmt.Sprintf("%s is older than the installed %s", target, installed)
}

// PermitCommand is what root runs to allow a downgrade to target.
func PermitCommand(target string) string {
	return fmt.Sprintf("echo %s | sudo tee %s", target, permitPath)
}

// PermitLifetime is how long a permit counts after root wrote it. One left
// behind must not let whoever can stage an upgrade go back much later.
const PermitLifetime = time.Hour

// readPermit returns the version root allows to go back to, "" if none or if
// it wasn't written within PermitLifetime. A permit that anyone else could
// have written is an error.
func readPermit(path string) (string, error) {
	v, written, err := readPermitFile(path)
	// A time ahead of the clock may be one that a host without a hardware
	// clock hasn't reached yet after a reboot, so it doesn't count either.
	if age := time.Since(written); err != nil || age > PermitLifetime || age < -time.Minute {
		return "", err
	}
	return v, nil
}

// readPermitFile returns a permit's version and when it was written, whatever
// its age.
func readPermitFile(path string) (string, time.Time, error) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if err := checkRootOwned(path); err != nil {
		return "", time.Time{}, err
	}
	b, err := os.ReadFile(path)
	return strings.TrimSpace(string(b)), fi.ModTime(), err
}

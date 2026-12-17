//go:build linux

package upgrade

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/runestack/rune/pkg/systemd"
)

// InstallApplier arms `rune upgrade` on this host: it copies the running
// binary to ApplierPath, writes the units that start it, and enables them. The
// installers run it as root, and so does the applier after a good upgrade. An
// error can also mean that all is in place but the host isn't ready yet.
func InstallApplier() error {
	runed, err := readLiveUnit()
	if err != nil {
		return err
	}
	if runed.MainPID == "0" && runed.EnvironmentFile != "" {
		self, _ := os.Executable()
		return fmt.Errorf("%s isn't running, and its data directory may be set in an EnvironmentFile=; start it, then run:  sudo %s install-upgrader", runedUnit, self)
	}
	stagingDir, err := runed.stagingDir()
	if err != nil {
		return err
	}
	// Staged for the version that has just been replaced.
	NewApplier(stagingDir).dropStaged()
	if err := makeStateDir(); err != nil {
		return err
	}
	units, err := systemd.RenderUpgradeUnits(systemd.UpgradeUnitOptions{
		StagingDir: stagingDir, ApplierPath: ApplierPath, PendingPath: pendingPath(), WorkDir: workDir(),
	})
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := checkRootOwned(self); err != nil {
		return err
	}
	dir := filepath.Dir(ApplierPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil { // the umask may have hidden it from runed
		return err
	}
	if err := checkRootOwned(dir); err != nil {
		return err
	}
	if err := copySynced(self, ApplierPath, 0o755); err != nil {
		return err
	}
	for name, text := range units {
		if err := writeSynced(filepath.Join(unitDir, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	if err := systemctl("enable", UpgradePathUnit, UpgradeResumeUnit); err != nil {
		return err
	}
	// restart, so that a path unit already running watches the new file.
	if err := systemctl("restart", UpgradePathUnit); err != nil {
		return err
	}
	return runed.Check()
}

// disarm removes what InstallApplier installed, for a release that has no
// applier. The resume unit is only disabled, not stopped: it may be what is
// running this.
func disarm() error {
	// systemd would go on listing one that failed, without its file.
	_ = systemctl("reset-failed", UpgradePathUnit, UpgradeServiceUnit, UpgradeResumeUnit)
	err := systemctl("disable", "--now", UpgradePathUnit)
	if rerr := systemctl("disable", UpgradeResumeUnit); err == nil {
		err = rerr
	}
	for _, p := range []string{
		filepath.Join(unitDir, UpgradePathUnit), filepath.Join(unitDir, UpgradeServiceUnit),
		filepath.Join(unitDir, UpgradeResumeUnit), ApplierPath,
	} {
		if rerr := os.Remove(p); rerr != nil && !os.IsNotExist(rerr) && err == nil {
			err = rerr
		}
	}
	if rerr := systemctl("daemon-reload"); err == nil {
		err = rerr
	}
	if err != nil {
		return fmt.Errorf("removing the units of `rune upgrade`: %w", err)
	}
	return nil
}

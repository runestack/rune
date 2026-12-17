package upgrade

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/runestack/rune/pkg/systemd"
)

const grpcAddrEnv = "RUNE_SERVER_GRPC_ADDRESS="

// LiveUnit is what systemd says about the running runed.service. Its answer is
// the source of truth: the unit file alone would miss drop-ins.
type LiveUnit struct {
	systemd.UnitOptions // User is empty if runed runs as root

	// GRPCAddr is runed's bind address if a flag or Environment= sets it.
	GRPCAddr string
	// Ambient is the unit's AmbientCapabilities=.
	Ambient string
	// MainPID is the unit's main process, "0" if it isn't running.
	MainPID string
}

// readLiveUnit asks systemd about runed.service.
func readLiveUnit() (LiveUnit, error) {
	out, err := exec.Command("systemctl", "show", runedUnit, "-p", "User", "-p", "Group", "-p", "ExecStart",
		"-p", "Environment", "-p", "AmbientCapabilities", "-p", "MainPID").Output()
	if err != nil {
		return LiveUnit{}, fmt.Errorf("systemctl show %s: %w", runedUnit, err)
	}
	return ParseLiveUnit(string(out)), nil
}

// ParseLiveUnit parses `systemctl show` output. ExecStart's format is:
//
//	ExecStart={ path=/usr/local/bin/runed ; argv[]=/usr/local/bin/runed --config /etc/rune/runefile.toml ; ignore_errors=no ; ... }
func ParseLiveUnit(out string) LiveUnit {
	var u LiveUnit
	// Collected separately so precedence does not depend on the order
	// systemctl happens to print the properties in.
	var flagAddr, envAddr string
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "User":
			u.User = v
		case "Group":
			u.Group = v
		case "AmbientCapabilities":
			u.Ambient = v
		case "MainPID":
			u.MainPID = v
		case "ExecStart":
			u.BinaryPath, u.ConfigPath, flagAddr = parseExecStartShow(v)
		case "Environment":
			// runed resolves its bind address flag > env > runefile, so an
			// Environment= (typically from a drop-in) outranks the file.
			for _, kv := range strings.Fields(v) {
				if a, ok := strings.CutPrefix(kv, grpcAddrEnv); ok {
					envAddr = a
				}
			}
		}
	}
	u.GRPCAddr = flagAddr
	if u.GRPCAddr == "" {
		u.GRPCAddr = envAddr
	}
	return u
}

// Check refuses a host where an upgrade can't work, or can't be trusted to.
func (u LiveUnit) Check() error {
	if filepath.Base(u.BinaryPath) != "runed" {
		return fmt.Errorf("%s starts %s, which isn't runed itself, so `rune upgrade` can't tell what to replace", runedUnit, u.BinaryPath)
	}
	// Replacing the binary loses its file capabilities, so what runed needs
	// for ports below 1024 must come from the unit.
	if u.User != "" && u.User != "root" && u.Ambient == "" {
		return fmt.Errorf("%s runs runed as %s without AmbientCapabilities=, so after an upgrade it couldn't use ports below 1024", runedUnit, u.User)
	}
	if err := checkRootOwned(u.BinaryPath); err != nil {
		return err
	}
	return checkRootOwned(ApplierPath)
}

// Runefile is the one runed loads: the unit's --config, else the first in its
// working directory or /etc/rune.
func (u LiveUnit) Runefile() (string, error) {
	candidates := []string{u.ConfigPath}
	if u.ConfigPath == "" {
		candidates = nil
		for _, dir := range []string{filepath.Join("/proc", u.MainPID, "cwd"), "/etc/rune"} {
			for _, ext := range []string{"toml", "yaml", "yml"} {
				candidates = append(candidates, filepath.Join(dir, "runefile."+ext))
			}
		}
	}
	var first error
	for _, p := range candidates {
		f, err := os.Open(p)
		if err == nil {
			_ = f.Close()
			return p, nil
		}
		if first == nil {
			first = err
		}
	}
	return "", fmt.Errorf("runed has no runefile it can read: %w", first)
}

// parseExecStartShow parses the `{ path=... ; argv[]=... ; ... }` body of
// a systemctl-show ExecStart property.
func parseExecStartShow(body string) (binPath, configPath, grpcAddr string) {
	for _, part := range strings.Split(strings.Trim(body, "{} "), ";") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "path="); ok {
			binPath = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(part, "argv[]="); ok {
			args := strings.Fields(v)
			if v, ok := execStartFlag(args, "--config"); ok {
				configPath = v
			}
			if v, ok := execStartFlag(args, "--grpc-addr"); ok {
				grpcAddr = v
			}
		}
	}
	return binPath, configPath, grpcAddr
}

// execStartFlag finds want in an ExecStart argv, accepting both
// "--flag value" and "--flag=value", and a single leading dash for either
// (Go's flag package does). unitRefreshUnsafe normalises the same way: if
// the two disagree, the guard certifies a refresh whose render then drops
// the value.
func execStartFlag(args []string, want string) (string, bool) {
	val, found := "", false
	for i, a := range args {
		// Only actual flags: without this a bare value that happens to
		// read "config" would be taken for the flag, and the token after
		// it for its value. unitDirectives guards the same way, and the
		// two must agree or the guard certifies a refresh whose render
		// then drops the value.
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, inline, hasInline := strings.Cut(a, "=")
		if "--"+strings.TrimLeft(name, "-") != want {
			continue
		}
		// Keep scanning: Go's flag package takes the LAST occurrence, so
		// returning the first would hand the applier a different runefile
		// than the one runed reads.
		switch {
		case hasInline:
			val, found = inline, true
		case i+1 < len(args):
			val, found = args[i+1], true
		}
	}
	return val, found
}

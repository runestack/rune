package upgrade

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/systemd"
)

// LiveUnit is what systemd says about the running runed.service. Its answer is
// the source of truth: the unit file alone would miss drop-ins.
type LiveUnit struct {
	systemd.UnitOptions // User is empty if runed runs as root

	// GRPCAddr and DataDir are set if a flag or Environment= sets them.
	GRPCAddr, DataDir string
	// Ambient is the unit's AmbientCapabilities=.
	Ambient string
	// WorkingDir is where runed resolves relative paths.
	WorkingDir string
	// MainPID is the unit's main process, "0" if it isn't running.
	MainPID string
}

// readLiveUnit asks systemd about runed.service.
func readLiveUnit() (LiveUnit, error) {
	out, err := exec.Command("systemctl", "show", runedUnit, "-p", "User", "-p", "Group", "-p", "ExecStart",
		"-p", "Environment", "-p", "AmbientCapabilities", "-p", "WorkingDirectory", "-p", "MainPID").Output()
	if err != nil {
		return LiveUnit{}, fmt.Errorf("systemctl show %s: %w", runedUnit, err)
	}
	u := ParseLiveUnit(string(out))
	// systemctl doesn't show what an EnvironmentFile= sets. The process has it.
	if env, err := os.ReadFile(filepath.Join("/proc", u.MainPID, "environ")); err == nil {
		u.fromEnv(strings.Split(string(env), "\x00"))
	}
	return u, nil
}

// ParseLiveUnit parses `systemctl show` output. ExecStart's format is:
//
//	ExecStart={ path=/usr/local/bin/runed ; argv[]=/usr/local/bin/runed --config /etc/rune/runefile.toml ; ignore_errors=no ; ... }
func ParseLiveUnit(out string) LiveUnit {
	u := LiveUnit{WorkingDir: "/"}
	var args, env []string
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
		case "WorkingDirectory":
			if v = strings.TrimLeft(v, "!-"); filepath.IsAbs(v) {
				u.WorkingDir = v
			}
		case "ExecStart":
			u.BinaryPath, args = parseExecStartShow(v)
		case "Environment":
			env = strings.Fields(v)
		}
	}
	u.ConfigPath = u.abs(execStartFlag(args, "--config"))
	u.GRPCAddr = execStartFlag(args, "--grpc-addr")
	u.DataDir = execStartFlag(args, "--data-dir")
	u.fromEnv(env)
	return u
}

// fromEnv takes settings from runed's environment, which a flag outranks.
func (u *LiveUnit) fromEnv(env []string) {
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case k == "RUNE_SERVER_GRPC_ADDRESS" && u.GRPCAddr == "":
			u.GRPCAddr = v
		case k == "RUNE_DATA_DIR" && u.DataDir == "":
			u.DataDir = v
		}
	}
}

func (u LiveUnit) abs(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(u.WorkingDir, path)
}

// Check refuses a host where an upgrade can't work, or can't be trusted to. It
// returns the address at which the health check finds runed. runed calls it
// before it downloads anything, and the applier before it changes anything.
func (u LiveUnit) Check() (grpcAddr string, err error) {
	if filepath.Base(u.BinaryPath) != "runed" {
		return "", fmt.Errorf("%s starts %s, which isn't runed itself, so `rune upgrade` can't tell what to replace", runedUnit, u.BinaryPath)
	}
	// Replacing the binary loses its file capabilities, so what runed needs
	// for ports below 1024 must come from the unit.
	if u.User != "" && u.User != "root" && u.Ambient == "" {
		return "", fmt.Errorf("%s has no AmbientCapabilities=, so after an upgrade runed couldn't use ports below 1024; upgrade-server.sh --refresh-unit adds it", runedUnit)
	}
	for _, p := range []string{u.BinaryPath, ApplierPath, stateDir} {
		if err := checkRootOwned(p); err != nil {
			return "", err
		}
	}
	cfg, err := u.config()
	if err != nil {
		return "", err
	}
	addr := u.GRPCAddr
	if addr == "" {
		addr = cfg.Server.GRPCAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("runed's gRPC address %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// config loads the runefile that runed loads: the unit's --config, else the
// first in its working directory or /etc/rune.
func (u LiveUnit) config() (*config.Config, error) {
	candidates := []string{u.ConfigPath}
	if u.ConfigPath == "" {
		candidates = nil
		for _, dir := range []string{u.WorkingDir, "/etc/rune"} {
			for _, ext := range []string{"toml", "yaml", "yml"} {
				candidates = append(candidates, filepath.Join(dir, "runefile."+ext))
			}
		}
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return config.Load(p)
		}
	}
	return nil, fmt.Errorf("found no runefile for runed; looked for %s", strings.Join(candidates, ", "))
}

// stagingDir is where runed stages an upgrade.
func (u LiveUnit) stagingDir() (string, error) {
	dir := u.DataDir
	if dir == "" {
		cfg, err := u.config()
		if err != nil {
			return "", err
		}
		dir = cfg.DataDir
	}
	return StagingDir(u.abs(dir)), nil
}

// parseExecStartShow parses the `{ path=... ; argv[]=... ; ... }` body of
// a systemctl-show ExecStart property.
func parseExecStartShow(body string) (binPath string, args []string) {
	for _, part := range strings.Split(strings.Trim(body, "{} "), ";") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "path="); ok {
			binPath = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(part, "argv[]="); ok {
			args = strings.Fields(v)
		}
	}
	return binPath, args
}

// execStartFlag finds want in an ExecStart argv, accepting both
// "--flag value" and "--flag=value", and a single leading dash for either
// (Go's flag package does). unitRefreshUnsafe normalises the same way: if
// the two disagree, the guard certifies a refresh whose render then drops
// the value.
func execStartFlag(args []string, want string) string {
	val := ""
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
			val = inline
		case i+1 < len(args):
			val = args[i+1]
		}
	}
	return val
}

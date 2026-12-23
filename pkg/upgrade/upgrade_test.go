package upgrade

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/types"
)

func TestParseChecksums_DistPrefixAndLookup(t *testing.T) {
	// Real shape: `sha256sum dist/*.tar.gz` emits dist/-prefixed paths.
	in := strings.Repeat("a", 64) + "  dist/rune_linux_amd64.tar.gz\n" +
		strings.Repeat("b", 64) + "  dist/rune-cli_darwin_arm64.tar.gz\n"
	cs, err := ParseChecksums(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	d, err := cs.Digest("rune_linux_amd64.tar.gz")
	if err != nil || d != strings.Repeat("a", 64) {
		t.Fatalf("digest lookup through dist/ prefix failed: %q %v", d, err)
	}
	// A missing asset is a hard error, never a silent skip.
	if _, err := cs.Digest("rune_linux_arm64.tar.gz"); err == nil {
		t.Fatal("missing digest must error")
	}
}

func TestParseChecksums_RejectsMalformedAndEmpty(t *testing.T) {
	if _, err := ParseChecksums(strings.NewReader("nonsense\n")); err == nil {
		t.Fatal("malformed line must error")
	}
	if _, err := ParseChecksums(strings.NewReader("")); err == nil {
		t.Fatal("empty checksums must error")
	}
}

func TestCompareVersions_DevPrereleaseIsNumeric(t *testing.T) {
	// The whole reason for a semver library: dev.150 > dev.16.
	c, err := CompareVersions("v0.0.1-dev.150", "v0.0.1-dev.16")
	if err != nil || c != 1 {
		t.Fatalf("dev.150 vs dev.16 = %d, %v; want 1", c, err)
	}
	if _, err := ParseVersion("dev"); err == nil {
		t.Fatal("a from-source \"dev\" version must not parse")
	}
}

func TestCheckTarget_OnlyReleaseTags(t *testing.T) {
	for _, v := range []string{"v0.0.1-dev.153", "v0.0.1-dev.0", "v0.1.0", "v1.0.0", "v10.20.30-dev.4"} {
		if err := CheckTarget(v); err != nil {
			t.Errorf("%s refused: %v", v, err)
		}
	}
	// A label that sorts after "dev" would count as newer than any dev.N.
	for _, v := range []string{"v0.0.1-test.1", "v0.0.1-rc.1", "v0.0.1-dev.1.2", "v0.0.1-dev", "0.0.1-dev.153",
		"v0.0.1-dev.153+build", "v0.0.1-dev.01", "v01.0.0", "v0.0.1-dev.153-3-gabc1234", "dev", "latest", ""} {
		if err := CheckTarget(v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestResolveNewest_SkipsOtherTags(t *testing.T) {
	list := `[{"tag_name":"v0.0.1-test.1","assets":[{"name":"checksums.txt"},{"name":"a"}]},
		{"tag_name":"v0.0.1-dev.154","assets":[{"name":"checksums.txt"},{"name":"a"}]}]`
	hc := &http.Client{Transport: serveFiles{"releases": []byte(list)}}
	got, err := ResolveNewest(t.Context(), hc, "a")
	if err != nil || got != "v0.0.1-dev.154" {
		t.Fatalf("got %q, %v; want v0.0.1-dev.154", got, err)
	}
}

func TestManifestStale(t *testing.T) {
	m := &Manifest{Version: "v0.0.1-dev.150", StagedAt: time.Now().Add(-20 * time.Minute)}
	if !m.Stale(time.Now()) {
		t.Fatal("20-minute-old manifest must be stale (reboot must not replay old upgrades)")
	}
	m.StagedAt = time.Now()
	if m.Stale(time.Now()) {
		t.Fatal("fresh manifest must not be stale")
	}
}

func TestPreconditionReasonRoundTrip(t *testing.T) {
	e := &PreconditionError{Reason: ReasonUnitsMissing, Detail: "x"}
	// The slug must survive being wrapped into a gRPC status message.
	if got := PreconditionReason("rpc error: code = FailedPrecondition desc = " + e.Error()); got != ReasonUnitsMissing {
		t.Fatalf("reason round-trip: %q", got)
	}
	if PreconditionReason("no slug here") != "" {
		t.Fatal("absent slug must yield empty")
	}
}

func TestCheckUnits_Preconditions(t *testing.T) {
	dataDir := t.TempDir()
	setVar(t, &unitDir, t.TempDir())
	s := &Stager{DataDir: dataDir}

	err := s.checkUnits()
	var pe *PreconditionError
	if !errors.As(err, &pe) || pe.Reason != ReasonUnitsMissing {
		t.Fatalf("missing units: %v", err)
	}

	// Path unit watching the WRONG dir (data_dir moved after install)
	// must refuse — staging into an unwatched dir is a silent wedge.
	writeUnit := func(pathExists string) {
		os.WriteFile(filepath.Join(unitDir, UpgradePathUnit),
			[]byte("[Path]\nPathExists="+pathExists+"\n"), 0o644)
		os.WriteFile(filepath.Join(unitDir, UpgradeServiceUnit), []byte("[Service]\n"), 0o644)
		os.WriteFile(filepath.Join(unitDir, UpgradeResumeUnit), []byte("[Service]\n"), 0o644)
	}
	writeUnit("/somewhere/else/ready")
	err = s.checkUnits()
	if !errors.As(err, &pe) || pe.Reason != ReasonUnitsMissing {
		t.Fatalf("mismatched watch dir: %v", err)
	}

	writeUnit(ReadyPath(dataDir))
	if err := s.checkUnits(); err != nil {
		t.Fatalf("correct units must pass: %v", err)
	}
}

func TestUntarBinaries_ExtractsOnlyWanted(t *testing.T) {
	dir := t.TempDir()
	tarball := filepath.Join(dir, "a.tgz")
	f, _ := os.Create(tarball)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	add := func(name, content string) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg})
		tw.Write([]byte(content))
	}
	add("rune", "cli-bytes")
	add("../evil", "traversal")
	add("runed", "daemon-bytes")
	tw.Close()
	gz.Close()
	f.Close()

	outRune := filepath.Join(dir, "rune.out")
	outRuned := filepath.Join(dir, "runed.out")
	if err := untarBinaries(tarball, map[string]string{"rune": outRune, "runed": outRuned}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outRuned); string(b) != "daemon-bytes" {
		t.Fatalf("runed content: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "evil")); !os.IsNotExist(err) {
		t.Fatal("path traversal entry must not be written")
	}

	// A tarball missing a wanted binary is an error.
	if err := untarBinaries(tarball, map[string]string{"missing": filepath.Join(dir, "x")}); err == nil {
		t.Fatal("missing wanted entry must error")
	}
}

func TestParseLiveUnit(t *testing.T) {
	u := ParseLiveUnit("User=custom\nGroup=customgrp\nAmbientCapabilities=cap_net_admin\nMainPID=42\n"+
		"ExecStart={ path=/opt/rune/runed ; argv[]=/opt/rune/runed --config /etc/rune/custom.toml ; ignore_errors=no }\n", nil)
	want := LiveUnit{Ambient: "cap_net_admin", MainPID: "42", WorkingDir: "/"}
	want.User, want.Group, want.BinaryPath, want.ConfigPath = "custom", "customgrp", "/opt/rune/runed", "/etc/rune/custom.toml"
	if u != want {
		t.Fatalf("got %+v, want %+v", u, want)
	}
}

// The health check must ask where runed listens: flag, then environment.
// Otherwise a healthy upgrade is rolled back.
func TestParseLiveUnit_BindAddress(t *testing.T) {
	const env = "Environment=RUNE_SERVER_GRPC_ADDRESS=0.0.0.0:9001 OTHER=x\n"
	const flag = "ExecStart={ path=/x ; argv[]=/x --grpc-addr 127.0.0.1:9999 }\n"
	for out, want := range map[string]string{
		flag:                                  "127.0.0.1:9999",
		env:                                   "0.0.0.0:9001",
		env + flag:                            "127.0.0.1:9999", // whatever order systemctl prints them in
		flag + env:                            "127.0.0.1:9999",
		"ExecStart={ path=/x ; argv[]=/x }\n": "",
	} {
		if got := ParseLiveUnit(out, nil).GRPCAddr; got != want {
			t.Errorf("%q: got %q, want %q", out, got, want)
		}
	}
}

// The installers ask where runed stages upgrades, and the units watch that.
func TestLiveUnit_StagingDir(t *testing.T) {
	runefile := filepath.Join(t.TempDir(), "runefile.yaml")
	if err := os.WriteFile(runefile, []byte("data_dir: /from/runefile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const exec = "ExecStart={ path=/x ; argv[]=/x --config %s %s }\n"
	for _, c := range []struct{ unit, want string }{
		{fmt.Sprintf(exec, runefile, "--data-dir /from/flag") + "Environment=RUNE_DATA_DIR=/from/env\n", "/from/flag/upgrade"},
		{"Environment=RUNE_DATA_DIR=/from/env\n" + fmt.Sprintf(exec, runefile, ""), "/from/env/upgrade"},
		{fmt.Sprintf(exec, runefile, ""), "/from/runefile/upgrade"},
		{fmt.Sprintf(exec, filepath.Base(runefile), "") + "WorkingDirectory=" + filepath.Dir(runefile) + "\n", "/from/runefile/upgrade"},
		{fmt.Sprintf(exec, runefile, "--data-dir data") + "WorkingDirectory=/srv\n", "/srv/data/upgrade"},
	} {
		if got, err := ParseLiveUnit(c.unit, nil).stagingDir(); err != nil || got != c.want {
			t.Errorf("%q: got %q, %v; want %q", c.unit, got, err, c.want)
		}
	}
}

// systemd lets an EnvironmentFile= win over Environment=, and only the running
// process shows what the file says.
func TestParseLiveUnit_ProcessEnvironmentWins(t *testing.T) {
	out := "ExecStart={ path=/x ; argv[]=/x }\nEnvironment=RUNE_DATA_DIR=/unit RUNE_SERVER_GRPC_ADDRESS=:1\nEnvironmentFiles=/etc/rune/env (ignore_errors=no)\n"
	u := ParseLiveUnit(out, []string{"RUNE_DATA_DIR=/file", ""})
	if u.DataDir != "/file" || u.GRPCAddr != ":1" || u.EnvironmentFile == "" {
		t.Errorf("got %+v", u)
	}
}

func TestSanitizeServerDetail(t *testing.T) {
	if got := SanitizeServerDetail("ok\x1b[2K\nmore\x07"); got != "ok[2Kmore" {
		t.Fatalf("control bytes must be stripped, got %q", got)
	}
}

func TestParseLiveUnit_InlineValues(t *testing.T) {
	for _, out := range []string{
		"ExecStart={ path=/x ; argv[]=/x --config=/etc/rune/rune.yaml --grpc-addr=:9443 }\n",
		"ExecStart={ path=/x ; argv[]=/x -config=/etc/rune/rune.yaml -grpc-addr=:9443 }\n",
		"ExecStart={ path=/x ; argv[]=/x --config /etc/rune/rune.yaml --grpc-addr :9443 }\n",
	} {
		u := ParseLiveUnit(out, nil)
		cfg, addr := u.ConfigPath, u.GRPCAddr
		if cfg != "/etc/rune/rune.yaml" {
			t.Fatalf("config from %q = %q", out, cfg)
		}
		if addr != ":9443" {
			t.Fatalf("grpc addr from %q = %q", out, addr)
		}
	}
}

// As Go's flag package reads it: that's what runed uses.
func TestExecStartFlag_ValuesAndPrecedence(t *testing.T) {
	// A bare value that happens to read like a flag name is not a flag.
	cfg := ParseLiveUnit("ExecStart={ path=/x ; argv[]=/x --log-level config --dev-mode }\n", nil).ConfigPath
	if cfg != "" {
		t.Fatalf("a dash-less token must not be taken for --config, got %q", cfg)
	}
	// Go's flag package takes the last occurrence; so must we.
	cfg = ParseLiveUnit("ExecStart={ path=/x ; argv[]=/x --config /etc/a.toml --config /etc/b.toml }\n", nil).ConfigPath
	if cfg != "/etc/b.toml" {
		t.Fatalf("last occurrence must win, got %q", cfg)
	}
}

// emitted records events; the rest of events.EventLog isn't used here.
type emitted struct {
	events.EventLog
	got  []types.Event
	fail bool
}

func (e *emitted) Emit(_ context.Context, ev types.Event) error {
	if e.fail {
		return errors.New("shutting down")
	}
	e.got = append(e.got, ev)
	return nil
}

// A staging that runed didn't finish is recorded at the next start, once.
func TestStager_RecordInterrupted(t *testing.T) {
	dir := t.TempDir()
	log := &emitted{fail: true}
	s := &Stager{DataDir: dir, NodeID: "n1", EventLog: log}
	if err := os.MkdirAll(StagingDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(requestPath(dir), []byte(`{"version":"v0.0.1-dev.151","requester":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.RecordInterrupted()
	if _, err := os.Stat(requestPath(dir)); err != nil {
		t.Fatalf("the request went though nothing was recorded: %v", err)
	}
	log.fail = false
	s.RecordInterrupted()
	s.RecordInterrupted()
	if len(log.got) != 1 || log.got[0].Reason != "UpgradeNotStaged" ||
		!strings.Contains(log.got[0].Message, "requested by alice to v0.0.1-dev.151 wasn't staged: runed restarted") {
		t.Fatalf("events: %+v", log.got)
	}
	if _, err := os.Stat(StagingDir(dir)); !os.IsNotExist(err) {
		t.Errorf("the partial staging stayed: %v", err)
	}

	// One that was staged is for the applier to report.
	log.got = nil
	if err := os.MkdirAll(StagingDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	for p, b := range map[string]string{requestPath(dir): `{"version":"v0.0.1-dev.151","requester":"alice"}`, ReadyPath(dir): "v0.0.1-dev.151\n"} {
		if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.RecordInterrupted()
	if len(log.got) != 0 {
		t.Errorf("recorded a staged upgrade as not staged: %+v", log.got)
	}
	if _, err := os.Stat(ReadyPath(dir)); err != nil {
		t.Errorf("the staged upgrade went: %v", err)
	}
}

func TestStage_RecordsARefusal(t *testing.T) {
	log := &emitted{}
	s := &Stager{DataDir: t.TempDir(), NodeID: "n1", EventLog: log}
	err := s.Stage(t.Context(), "v0.0.1-test.1"+strings.Repeat("x", 4096), strings.Repeat("a", 64), "alice")
	if err == nil || !strings.Contains(err.Error(), "isn't a Rune release") {
		t.Fatalf("got %v; want the release-tag refusal", err)
	}
	if len(log.got) != 1 || log.got[0].Reason != "UpgradeNotStaged" || log.got[0].Level != types.EventLevelWarn ||
		!strings.Contains(log.got[0].Message, "alice") || len(log.got[0].Message) > 600 {
		t.Fatalf("events: %+v", log.got)
	}
}

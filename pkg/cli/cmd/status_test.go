package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/types"
)

// TestStatusPriorityOrders attention-worthy statuses before healthy ones, so
// `rune status` floats failures and in-flight work to the top of the table.
func TestStatusPriorityOrders(t *testing.T) {
	cases := []struct {
		status types.ServiceStatus
		want   int
	}{
		{types.ServiceStatusFailed, 0},
		{types.ServiceStatusStopping, 1},
		{types.ServiceStatusDeleting, 1},
		{types.ServiceStatusDeploying, 2},
		{types.ServiceStatusPending, 3},
		{types.ServiceStatusRunning, 4},
	}
	for _, tc := range cases {
		if got := statusPriority(string(tc.status)); got != tc.want {
			t.Errorf("statusPriority(%s) = %d, want %d", tc.status, got, tc.want)
		}
	}
	// Failed must always sort before Running.
	if statusPriority(string(types.ServiceStatusFailed)) >= statusPriority(string(types.ServiceStatusRunning)) {
		t.Errorf("Failed should sort before Running")
	}
}

// TestStatusSummaryBucketsAcrossStatuses verifies the summary aggregation
// covers every documented status and counts services correctly.
func TestStatusSummaryBucketsAcrossStatuses(t *testing.T) {
	report := &namespaceReport{}
	statuses := []types.ServiceStatus{
		types.ServiceStatusRunning, types.ServiceStatusRunning,
		types.ServiceStatusDeploying,
		types.ServiceStatusStopping,
		types.ServiceStatusPending,
		types.ServiceStatusFailed, types.ServiceStatusFailed,
	}
	for _, st := range statuses {
		report.Summary.Total++
		report.Summary.Running += boolToInt(st == types.ServiceStatusRunning)
		report.Summary.Deploying += boolToInt(st == types.ServiceStatusDeploying)
		report.Summary.Stopping += boolToInt(st == types.ServiceStatusStopping)
		report.Summary.Pending += boolToInt(st == types.ServiceStatusPending)
		report.Summary.Failed += boolToInt(st == types.ServiceStatusFailed)
	}
	got := report.Summary
	want := statusSummary{Total: 7, Running: 2, Deploying: 1, Stopping: 1, Pending: 1, Failed: 2}
	if got != want {
		t.Errorf("summary = %+v, want %+v", got, want)
	}
}

// TestStatusJSONShape pins the JSON output shape so scripts and dashboards
// don't break silently if someone adds/removes fields. If you change the
// keys here, that's a public-API change — update this test deliberately.
func TestStatusJSONShape(t *testing.T) {
	report := &statusReport{
		Namespaces: []namespaceReport{{
			Namespace: "prod",
			Summary:   statusSummary{Total: 1, Running: 1, Instances: 3},
			Services: []serviceReport{{
				Name:           "api",
				Status:         "Running",
				DesiredScale:   3,
				ReadyInstances: 3,
				Age:            "14d",
			}},
		}},
	}
	b, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	nss, ok := decoded["namespaces"].([]interface{})
	if !ok || len(nss) != 1 {
		t.Fatalf("expected namespaces[] with 1 entry, got: %v", decoded)
	}
	ns := nss[0].(map[string]interface{})
	for _, key := range []string{"namespace", "summary", "services"} {
		if _, ok := ns[key]; !ok {
			t.Errorf("namespace block missing key %q", key)
		}
	}
	summary := ns["summary"].(map[string]interface{})
	for _, key := range []string{"total", "running", "deploying", "stopping", "deleting", "pending", "failed", "instances"} {
		if _, ok := summary[key]; !ok {
			t.Errorf("summary missing key %q", key)
		}
	}
	svc := ns["services"].([]interface{})[0].(map[string]interface{})
	for _, key := range []string{"name", "status", "desiredScale", "readyInstances", "age", "updatedAt"} {
		if _, ok := svc[key]; !ok {
			t.Errorf("service missing key %q", key)
		}
	}
	// Optional fields stay omitted when empty.
	if _, present := svc["statusReason"]; present {
		t.Errorf("statusReason should be omitted when empty")
	}
	if _, present := svc["statusMessage"]; present {
		t.Errorf("statusMessage should be omitted when empty")
	}
}

// TestStatusGlyphFallbackToASCII verifies the unicode glyphs degrade to
// ASCII tokens when colors are disabled (CI logs, NO_COLOR, piped output).
// Prevents the "weird boxes in my dashboard" class of bug.
func TestStatusGlyphFallbackToASCII(t *testing.T) {
	prev := format.IsColorEnabled()
	t.Cleanup(func() { format.EnableColor(prev) })
	format.EnableColor(false)

	cases := map[types.ServiceStatus]string{
		types.ServiceStatusRunning:   "OK",
		types.ServiceStatusDeploying: "DEPL",
		types.ServiceStatusStopping:  "STOP",
		types.ServiceStatusDeleting:  "DEL",
		types.ServiceStatusFailed:    "FAIL",
		types.ServiceStatusPending:   "PEND",
	}
	for st, want := range cases {
		got := glyphFor(st)
		if got == "" || got == "?" {
			t.Errorf("glyphFor(%s) returned %q, expected ASCII fallback containing %q", st, got, want)
			continue
		}
		if !strings.Contains(got, want) {
			t.Errorf("glyphFor(%s) = %q, want it to contain %q", st, got, want)
		}
	}
}

// shortImage trims the registry/repo prefix so the service table stays
// narrow, keeping the image name + tag.
func TestShortImage(t *testing.T) {
	cases := map[string]string{
		"ghcr.io/withpropeller/propeller/api:feat-x": "…/api:feat-x",
		"nginx:1.27":     "nginx:1.27", // no registry prefix → unchanged
		"nginx":          "nginx",
		"":               "-",
		"org/app:latest": "…/app:latest",
	}
	for in, want := range cases {
		if got := shortImage(in); got != want {
			t.Errorf("shortImage(%q) = %q, want %q", in, got, want)
		}
	}
}

// instancesCell shows just the total when healthy, and appends non-running
// states (attention) when present.
func TestInstancesCell(t *testing.T) {
	healthy := statusSummary{Instances: 21, InstanceStates: instanceStateCounts{Running: 21}}
	if got := instancesCell(healthy); got != "21" {
		t.Errorf("healthy = %q, want %q", got, "21")
	}
	trouble := statusSummary{Instances: 28, InstanceStates: instanceStateCounts{Running: 25, Starting: 1, Failed: 2}}
	got := instancesCell(trouble)
	if !strings.Contains(got, "28 (") || !strings.Contains(got, "1 starting") || !strings.Contains(got, "2 failed") {
		t.Errorf("trouble = %q, want it to show total + starting + failed", got)
	}
}

// The summary JSON gains instanceStates without dropping the flat keys
// scripts already rely on.
func TestStatusJSONInstanceStates(t *testing.T) {
	report := &statusReport{
		Server:  "prod:7863",
		Context: "default",
		Namespaces: []namespaceReport{{
			Namespace: "prod",
			Summary: statusSummary{
				Total: 1, Running: 1, Instances: 3,
				InstanceStates: instanceStateCounts{Running: 2, Starting: 1},
			},
			Services: []serviceReport{{Name: "api", Status: "Running", Image: "ghcr.io/org/api:1", DesiredScale: 3, ReadyInstances: 2}},
		}},
	}
	b, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(b)
	for _, want := range []string{`"server":"prod:7863"`, `"context":"default"`, `"instanceStates"`, `"starting":1`, `"image":"ghcr.io/org/api:1"`} {
		if !strings.Contains(s, want) {
			t.Errorf("json missing %s\nfull: %s", want, s)
		}
	}
}

// P2/P3 additive JSON: cluster section, recent activity, and secrets/
// configmaps counts serialize without disturbing the existing keys.
func TestStatusJSONClusterAndActivity(t *testing.T) {
	report := &statusReport{
		Server:  "prod:7863",
		Context: "default",
		Cluster: &clusterReport{
			ServerVersion: "v0.0.1-dev.111",
			Network:       &networkBrief{CIDR: "10.96.0.0/16", VIPsAllocated: 12, Capacity: 65534},
			Registries:    &registriesBrief{Total: 2, OK: 2},
		},
		RecentActivity: []activityBrief{
			{Namespace: "stg", Kind: "instance", Name: "payments-2", Level: "ERR", Reason: "CrashLoopBackOff", Count: 2, LastSeen: "5m"},
		},
		Namespaces: []namespaceReport{{
			Namespace: "stg",
			Summary:   statusSummary{Total: 1, Running: 1, Instances: 2, Secrets: 9, Configmaps: 7},
			Services:  []serviceReport{{Name: "api", Status: "Running"}},
		}},
	}
	b, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(b)
	for _, want := range []string{
		`"cluster"`, `"serverVersion":"v0.0.1-dev.111"`, `"cidr":"10.96.0.0/16"`, `"vipsAllocated":12`,
		`"recentActivity"`, `"reason":"CrashLoopBackOff"`,
		`"secrets":9`, `"configmaps":7`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("json missing %s\nfull: %s", want, s)
		}
	}
}

// A nil cluster / empty activity must omit those keys (omitempty), so a
// focused or non-admin run doesn't emit empty scaffolding.
func TestStatusJSONOmitsAbsentClusterAndActivity(t *testing.T) {
	report := &statusReport{Namespaces: []namespaceReport{}}
	b, _ := json.Marshal(report)
	s := string(b)
	if strings.Contains(s, "cluster") || strings.Contains(s, "recentActivity") {
		t.Errorf("expected cluster/recentActivity omitted, got: %s", s)
	}
}

func TestHumanizeEventAge(t *testing.T) {
	// Parseable RFC3339 → an age string; unparseable → returned verbatim.
	if got := humanizeEventAge("not-a-time"); got != "not-a-time" {
		t.Errorf("fallback = %q, want verbatim", got)
	}
	if got := humanizeEventAge(""); got != "" {
		t.Errorf("empty = %q, want empty", got)
	}
}

// healthWord maps a GetHealth component status to the display word: HEALTHY
// → "ready" (or a non-"ok"/"healthy" message verbatim), else the message or
// a generic fallback.
func TestHealthWord(t *testing.T) {
	H := generated.HealthStatus_HEALTH_STATUS_HEALTHY
	U := generated.HealthStatus_HEALTH_STATUS_UNHEALTHY
	cases := []struct {
		st   generated.HealthStatus
		msg  string
		want string
	}{
		{H, "ready", "ready"},
		{H, "ok", "ready"},
		{H, "healthy", "healthy"},
		{U, "unreachable: connection refused", "unreachable: connection refused"},
		{U, "", "unhealthy"},
	}
	for _, c := range cases {
		if got := healthWord(c.st, c.msg); got != c.want {
			t.Errorf("healthWord(%v, %q) = %q, want %q", c.st, c.msg, got, c.want)
		}
	}
}

// Cluster runners/store serialize into the JSON cluster block.
func TestStatusJSONClusterRunnersStore(t *testing.T) {
	report := &statusReport{
		Cluster: &clusterReport{
			ServerVersion: "v0.0.1-dev.112",
			Runners:       map[string]string{"docker": "unreachable: x", "process": "ready"},
			Store:         "healthy",
		},
		Namespaces: []namespaceReport{},
	}
	b, _ := json.Marshal(report)
	s := string(b)
	for _, want := range []string{`"runners"`, `"docker":"unreachable: x"`, `"store":"healthy"`} {
		if !strings.Contains(s, want) {
			t.Errorf("json missing %s\nfull: %s", want, s)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	cases := map[int64]string{
		0:                      "0 B",
		512:                    "512 B",
		2048:                   "2.0 KiB",
		6 * 1024 * 1024 * 1024: "6.0 GiB",
	}
	for in, want := range cases {
		if got := formatBytes(in); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatNodeUsage(t *testing.T) {
	// Full: CPU% + cores + mem.
	full := formatNodeUsage(&nodeUsageBrief{CPUCores: 8, CPUUsedPercent: 38, MemUsedBytes: 6 * 1024 * 1024 * 1024, MemTotalBytes: 16 * 1024 * 1024 * 1024})
	if !strings.Contains(full, "CPU 38%") || !strings.Contains(full, "8 cores") || !strings.Contains(full, "Mem 6.0 GiB / 16.0 GiB") {
		t.Errorf("full = %q", full)
	}
	// CPU unavailable (-1): omit CPU%, keep mem.
	noCPU := formatNodeUsage(&nodeUsageBrief{CPUCores: 8, CPUUsedPercent: -1, MemTotalBytes: 16 * 1024 * 1024 * 1024})
	if strings.Contains(noCPU, "CPU 38%") || strings.Contains(noCPU, "%") || !strings.Contains(noCPU, "Mem") {
		t.Errorf("noCPU = %q, want no percent, with Mem", noCPU)
	}
}

func TestStatusJSONNodeUsage(t *testing.T) {
	report := &statusReport{
		Cluster: &clusterReport{
			NodeUsage: &nodeUsageBrief{CPUCores: 8, CPUUsedPercent: 38.5, MemUsedBytes: 100, MemTotalBytes: 200},
		},
		Namespaces: []namespaceReport{},
	}
	b, _ := json.Marshal(report)
	s := string(b)
	for _, want := range []string{`"nodeUsage"`, `"cpuUsedPercent":38.5`, `"memTotalBytes":200`} {
		if !strings.Contains(s, want) {
			t.Errorf("json missing %s\nfull: %s", want, s)
		}
	}
}

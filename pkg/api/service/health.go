package service

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/hostcapacity"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/version"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RunnerHealthReporter reports per-runner readiness ("ready" or
// "unreachable: <reason>"). Satisfied by *manager.RunnerManager; kept as a
// local interface so the health service doesn't depend on the manager
// package (and stays nil-safe when no manager is wired, e.g. in tests).
type RunnerHealthReporter interface {
	RunnerHealth(ctx context.Context) map[string]string
}

// HealthService implements the gRPC HealthService.
type HealthService struct {
	generated.UnimplementedHealthServiceServer

	store   store.Store
	runners RunnerHealthReporter
	logger  log.Logger

	ready atomic.Bool

	// Optional cached capacity (single-node MVP)
	capacityCPU float64
	capacityMem int64
	hasCapacity bool

	warnings []func() []types.Warning
}

// AddWarnings adds a source for the "warnings" component type. It is called on
// every request, so it should report what is already known. Not safe once the
// server is running.
func (s *HealthService) AddWarnings(source func() []types.Warning) {
	s.warnings = append(s.warnings, source)
}

// askForWarnings keeps a source that panics from hiding what the others report.
func (s *HealthService) askForWarnings(source func() []types.Warning) (warnings []types.Warning) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("Could not collect some warnings", log.Any("panic", r), log.Str("stack", string(debug.Stack())))
			warnings = []types.Warning{{Code: "warnings-incomplete", Message: "some warnings could not be collected", Action: "see runed's log, and report this as a bug"}}
		}
	}()
	return source()
}

func (s *HealthService) getWarnings() *generated.GetHealthResponse {
	resp := &generated.GetHealthResponse{Status: &generated.Status{Code: int32(codes.OK), Message: "warnings"}}
	for _, source := range s.warnings {
		for _, w := range s.askForWarnings(source) {
			st := generated.HealthStatus_HEALTH_STATUS_DEGRADED
			if w.Error {
				st = generated.HealthStatus_HEALTH_STATUS_UNHEALTHY
			}
			resp.Warnings = append(resp.Warnings, &generated.HealthWarning{
				Code: w.Code, Status: st, Message: w.Message, Action: w.Action,
			})
		}
	}
	return resp
}

// NewHealthService creates a new HealthService. runners may be nil (the
// "runner" component then reports nothing rather than failing).
func NewHealthService(store store.Store, runners RunnerHealthReporter, logger log.Logger) *HealthService {
	hs := &HealthService{
		store:   store,
		runners: runners,
		logger:  logger.WithComponent("health-service"),
	}
	// Best-effort capacity detection at construction
	hs.DetectAndSetCapacity()
	return hs
}

// SetCapacity allows the API server to inject cached node capacity for reporting.
func (s *HealthService) SetCapacity(cpuCores float64, memBytes int64) {
	s.capacityCPU = cpuCores
	s.capacityMem = memBytes
	s.hasCapacity = true
}

// DetectAndSetCapacity runs capacity detection and caches the result in the service.
func (s *HealthService) DetectAndSetCapacity() {
	cpu, mem, err := s.detectNodeCapacity()
	if err != nil {
		s.logger.Warn("Capacity detection failed", log.Err(err))
		return
	}
	s.SetCapacity(cpu, mem)
	s.logger.Info("Node capacity detected",
		log.Float64("cpu_cores", cpu),
		log.Str("memory", s.formatMemory(mem)))
}

// detectNodeCapacity computes best-effort CPU cores and memory bytes for the host.
// Prefers cgroup v2 quotas if present; falls back to host capacity.
func (s *HealthService) detectNodeCapacity() (float64, int64, error) {
	cpu := s.detectCPUCores()
	mem := s.detectMemoryBytes()
	if mem == 0 {
		return cpu, 0, fmt.Errorf("unable to determine memory capacity")
	}
	return cpu, mem, nil
}

// detectCPUCores and detectMemoryBytes delegate to pkg/hostcapacity so
// this service and the agent's node record cannot disagree about how big
// the machine is.
func (s *HealthService) detectCPUCores() float64 { return hostcapacity.CPUCores() }

func (s *HealthService) detectMemoryBytes() int64 { return hostcapacity.MemoryBytes() }

// detectNodeUsage returns live CPU usage as a percentage of capacity
// (-1 when it can't be sampled, e.g. macOS) and memory used in bytes
// (working set; 0 when unavailable). Linux-focused, mirroring the cgroup
// /proc basis used for capacity detection so the two pair up.
func (s *HealthService) detectNodeUsage() (cpuPercent float64, memUsedBytes int64) {
	return s.detectCPUUsedPercent(), s.detectMemoryUsedBytes()
}

func (s *HealthService) detectMemoryUsedBytes() int64 {
	// cgroup v2 working set = memory.current - inactive_file (matches how
	// kubelet computes "used", excluding reclaimable page cache).
	if cur, ok := s.readInt64File("/sys/fs/cgroup/memory.current"); ok && cur > 0 {
		inactive := s.readCgroupStatField("/sys/fs/cgroup/memory.stat", "inactive_file")
		if ws := cur - inactive; ws > 0 {
			return ws
		}
		return cur
	}
	// Host basis: MemTotal - MemAvailable (excludes reclaimable cache).
	if used, ok := s.readProcMeminfoUsed("/proc/meminfo"); ok {
		return used
	}
	return 0
}

func (s *HealthService) detectCPUUsedPercent() float64 {
	cores := s.capacityCPU
	if cores <= 0 {
		cores = float64(runtime.NumCPU())
	}
	// cgroup v2: cpu.stat usage_usec is cumulative CPU-time (microseconds)
	// summed across cores. Sample twice; the delta over the wall interval
	// is the average cores used, normalized to % of capacity.
	if u0, ok := s.readCgroupCPUUsageUsec("/sys/fs/cgroup/cpu.stat"); ok {
		start := time.Now()
		time.Sleep(150 * time.Millisecond)
		if u1, ok2 := s.readCgroupCPUUsageUsec("/sys/fs/cgroup/cpu.stat"); ok2 && u1 >= u0 {
			wallUsec := float64(time.Since(start).Microseconds())
			if wallUsec > 0 && cores > 0 {
				return clampPercent((float64(u1-u0) / wallUsec) / cores * 100)
			}
		}
	}
	return -1
}

func clampPercent(p float64) float64 {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// readInt64File reads a file containing a single integer (e.g. cgroup
// memory.current). "max" or parse errors return ok=false.
func (s *HealthService) readInt64File(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v := strings.TrimSpace(string(data))
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// readCgroupStatField returns the value of a "key value" line in a cgroup
// stat file (memory.stat / cpu.stat), or 0 if absent.
func (s *HealthService) readCgroupStatField(path, key string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == key {
			if n, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

func (s *HealthService) readCgroupCPUUsageUsec(path string) (int64, bool) {
	if v := s.readCgroupStatField(path, "usage_usec"); v > 0 {
		return v, true
	}
	return 0, false
}

func (s *HealthService) readProcMeminfoUsed(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	var total, avail int64
	haveTotal, haveAvail := false, false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, perr := strconv.ParseInt(fields[1], 10, 64)
		if perr != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total, haveTotal = kb*1024, true
		case "MemAvailable:":
			avail, haveAvail = kb*1024, true
		}
	}
	if haveTotal && haveAvail && total >= avail {
		return total - avail, true
	}
	return 0, false
}

func (s *HealthService) formatMemory(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%dB", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei"}
	return fmt.Sprintf("%.1f%s", float64(bytes)/float64(div), units[exp])
}

// GetHealth retrieves health status of platform components.
func (s *HealthService) GetHealth(ctx context.Context, req *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	s.logger.Debug("GetHealth called", log.Str("component", req.ComponentType))

	// If no component type specified, default to API server health
	if req.ComponentType == "" {
		return s.getAPIServerHealth(ctx, req)
	}

	// Handle based on component type
	switch req.ComponentType {
	case "service":
		return s.getServiceHealth(ctx, req)
	case "instance":
		return s.getInstanceHealth(ctx, req)
	case "node":
		return s.getNodeHealth(ctx, req)
	case "api-server":
		return s.getAPIServerHealth(ctx, req)
	case "runner":
		return s.getRunnerHealth(ctx, req)
	case "store":
		return s.getStoreHealth(ctx, req)
	case "gpu":
		return s.getGPUHealth(ctx, req)
	case "warnings":
		return s.getWarnings(), nil
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unknown component type: %s", req.ComponentType)
	}
}

// getRunnerHealth reports one component per configured runner. "ready" maps
// to HEALTHY; anything else (e.g. "unreachable: <docker error>") maps to
// UNHEALTHY with the reason in Message. Empty when no runner manager is
// wired — the caller renders nothing rather than a fake "ready".
func (s *HealthService) getRunnerHealth(ctx context.Context, _ *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	var comps []*generated.ComponentHealth
	if s.runners != nil {
		now := time.Now().Format(time.RFC3339)
		for name, st := range s.runners.RunnerHealth(ctx) {
			hs := generated.HealthStatus_HEALTH_STATUS_HEALTHY
			if st != "ready" {
				hs = generated.HealthStatus_HEALTH_STATUS_UNHEALTHY
			}
			comps = append(comps, &generated.ComponentHealth{
				ComponentType: "runner",
				Id:            name,
				Name:          name,
				Status:        hs,
				Message:       st,
				Timestamp:     now,
			})
		}
	}
	return &generated.GetHealthResponse{
		Components: comps,
		Status:     &generated.Status{Code: int32(codes.OK), Message: "runner health"},
	}, nil
}

// getStoreHealth probes the store with a cheap, bounded namespace list.
// On a single node a wedged store usually means the server can't answer at
// all; this still catches a degraded-but-alive store (read-only, slow, near
// full) while the server keeps responding.
func (s *HealthService) getStoreHealth(ctx context.Context, _ *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	hs := generated.HealthStatus_HEALTH_STATUS_HEALTHY
	msg := "healthy"
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var nss []types.Namespace
	if err := s.store.List(probeCtx, types.ResourceTypeNamespace, "", &nss); err != nil {
		hs = generated.HealthStatus_HEALTH_STATUS_UNHEALTHY
		msg = err.Error()
	}
	return &generated.GetHealthResponse{
		Components: []*generated.ComponentHealth{{
			ComponentType: "store",
			Id:            "store",
			Name:          "store",
			Status:        hs,
			Message:       msg,
			Timestamp:     time.Now().Format(time.RFC3339),
		}},
		Status: &generated.Status{Code: int32(codes.OK), Message: "store health"},
	}, nil
}

// GetServerVersion returns build/version metadata for the running server
// binary. Intentionally cheap and unauthenticated so `rune version` can
// report it before the user has logged in.
func (s *HealthService) GetServerVersion(_ context.Context, _ *generated.GetServerVersionRequest) (*generated.GetServerVersionResponse, error) {
	ready := s.ready.Load()
	return &generated.GetServerVersionResponse{
		Version:   version.Version,
		Commit:    version.Commit,
		BuildTime: version.BuildTime,
		GoVersion: runtime.Version(),
		Os:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		Ready:     &ready,
	}, nil
}

// SetReady marks startup complete through the node phase. The control
// plane serves before the dataplane/volumes/ingress start, so upgrade
// verification (and anything else equating "answers" with "healthy") needs
// this bit, not just a version match. It must stay an in-memory atomic —
// GetServerVersion is public on every transport because it is free to
// serve, and a probe here would hand unauthenticated callers a
// store-hammering primitive.
func (s *HealthService) SetReady(v bool) { s.ready.Store(v) }

// getServiceHealth retrieves health for a service or services.
func (s *HealthService) getServiceHealth(ctx context.Context, req *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	var components []*generated.ComponentHealth

	if req.Name != "" {
		// Get health for a specific service
		var service types.Service
		if err := s.store.Get(ctx, types.ResourceTypeService, namespace, req.Name, &service); err != nil {
			if IsNotFound(err) {
				return nil, status.Errorf(codes.NotFound, "service not found: %s", req.Name)
			}
			s.logger.Error("Failed to get service", log.Err(err))
			return nil, status.Errorf(codes.Internal, "failed to get service: %v", err)
		}

		// Get instances for this service
		healthStatus, healthMessage := s.computeServiceHealthFromInstances(ctx, service.Name, namespace)

		component := &generated.ComponentHealth{
			ComponentType: "service",
			Id:            service.ID,
			Name:          service.Name,
			Namespace:     namespace,
			Status:        healthStatus,
			Message:       healthMessage,
			Timestamp:     time.Now().Format(time.RFC3339),
		}

		if req.IncludeChecks {
			// Include detailed check results if requested
			// This would extract from service.Health definitions and actual check results
			component.CheckResults = generateMockHealthCheckResults()
		}

		components = append(components, component)
	} else {
		// Get health for all services in the namespace
		var services []types.Service
		err := s.store.List(ctx, types.ResourceTypeService, namespace, &services)
		if err != nil {
			s.logger.Error("Failed to list services", log.Err(err))
			return nil, status.Errorf(codes.Internal, "failed to list services: %v", err)
		}

		for _, service := range services {

			healthStatus, healthMessage := s.computeServiceHealthFromInstances(ctx, service.Name, namespace)

			component := &generated.ComponentHealth{
				ComponentType: "service",
				Id:            service.ID,
				Name:          service.Name,
				Namespace:     namespace,
				Status:        healthStatus,
				Message:       healthMessage,
				Timestamp:     time.Now().Format(time.RFC3339),
			}

			if req.IncludeChecks {
				// Include detailed check results if requested
				component.CheckResults = generateMockHealthCheckResults()
			}

			components = append(components, component)
		}
	}

	return &generated.GetHealthResponse{
		Components: components,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: fmt.Sprintf("Retrieved health for %d services", len(components)),
		},
	}, nil
}

// instanceHealth maps an instance's status to its health.
func instanceHealth(st types.InstanceStatus) (generated.HealthStatus, string) {
	switch st {
	case types.InstanceStatusRunning:
		return generated.HealthStatus_HEALTH_STATUS_HEALTHY, "Instance running"
	case types.InstanceStatusPending, types.InstanceStatusCreated, types.InstanceStatusInitializing,
		types.InstanceStatusStarting, types.InstanceStatusTerminating:
		return generated.HealthStatus_HEALTH_STATUS_DEGRADED, string(st)
	case types.InstanceStatusStopped, types.InstanceStatusExited, types.InstanceStatusFailed,
		types.InstanceStatusDeleted, types.InstanceStatusStalled:
		return generated.HealthStatus_HEALTH_STATUS_UNHEALTHY, string(st)
	default:
		return generated.HealthStatus_HEALTH_STATUS_UNKNOWN, string(st)
	}
}

// getInstanceHealth retrieves health for an instance or instances.
func (s *HealthService) getInstanceHealth(ctx context.Context, req *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	var components []*generated.ComponentHealth

	if req.Name != "" {
		// Treat name as instance ID for retrieval
		inst, err := s.store.GetInstanceByID(ctx, namespace, req.Name)
		if err != nil {
			s.logger.Error("Failed to get instance", log.Err(err), log.Str("id", req.Name), log.Str("namespace", namespace))
			return nil, status.Errorf(codes.NotFound, "instance not found: %s", req.Name)
		}
		hs, msg := instanceHealth(inst.Status)
		comp := &generated.ComponentHealth{
			ComponentType: "instance",
			Id:            inst.ID,
			Name:          inst.Name,
			Namespace:     inst.Namespace,
			Status:        hs,
			Message:       msg,
			Timestamp:     time.Now().Format(time.RFC3339),
		}
		if req.IncludeChecks {
			comp.CheckResults = []*generated.HealthCheckResult{
				{
					Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_LIVENESS,
					Status:               hs,
					Message:              fmt.Sprintf("status=%s", inst.Status),
					Timestamp:            time.Now().Format(time.RFC3339),
					ConsecutiveSuccesses: 1,
					ConsecutiveFailures:  0,
				},
			}
		}
		components = append(components, comp)
	} else {
		// List all instances in namespace
		var instances []types.Instance
		if err := s.store.List(ctx, types.ResourceTypeInstance, namespace, &instances); err != nil {
			s.logger.Error("Failed to list instances", log.Err(err))
			return nil, status.Errorf(codes.Internal, "failed to list instances: %v", err)
		}
		for _, inst := range instances {
			hs, msg := instanceHealth(inst.Status)
			comp := &generated.ComponentHealth{
				ComponentType: "instance",
				Id:            inst.ID,
				Name:          inst.Name,
				Namespace:     inst.Namespace,
				Status:        hs,
				Message:       msg,
				Timestamp:     time.Now().Format(time.RFC3339),
			}
			if req.IncludeChecks {
				comp.CheckResults = []*generated.HealthCheckResult{
					{
						Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_LIVENESS,
						Status:               hs,
						Message:              fmt.Sprintf("status=%s", inst.Status),
						Timestamp:            time.Now().Format(time.RFC3339),
						ConsecutiveSuccesses: 1,
						ConsecutiveFailures:  0,
					},
				}
			}
			components = append(components, comp)
		}
	}

	return &generated.GetHealthResponse{
		Components: components,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: fmt.Sprintf("Retrieved health for %d instances", len(components)),
		},
	}, nil
}

// getNodeHealth retrieves health for a node or nodes.
func (s *HealthService) getNodeHealth(ctx context.Context, req *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	var components []*generated.ComponentHealth

	// MVP: Single-node synthetic health based on server capacity detection
	name := req.Name
	if name == "" {
		name = "local"
	}
	status := generated.HealthStatus_HEALTH_STATUS_HEALTHY
	msg := "Single-node"
	comp := &generated.ComponentHealth{
		ComponentType: "node",
		Id:            name,
		Name:          name,
		Status:        status,
		Message:       msg,
		Timestamp:     time.Now().Format(time.RFC3339),
	}
	// Structured capacity + live usage. cpu_used_percent = -1 signals the
	// usage probe couldn't run (e.g. macOS); the CLI then omits the CPU part.
	cpuPct, memUsed := s.detectNodeUsage()
	comp.Resources = &generated.NodeResources{
		CpuCores:       s.capacityCPU,
		MemTotalBytes:  s.capacityMem,
		CpuUsedPercent: cpuPct,
		MemUsedBytes:   memUsed,
	}
	if req.IncludeChecks && s.hasCapacity {
		comp.CheckResults = []*generated.HealthCheckResult{
			{
				Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_READINESS,
				Status:               status,
				Message:              fmt.Sprintf("capacity cpu_cores=%.3f mem_bytes=%d", s.capacityCPU, s.capacityMem),
				Timestamp:            time.Now().Format(time.RFC3339),
				ConsecutiveSuccesses: 1,
				ConsecutiveFailures:  0,
			},
		}
	}
	components = append(components, comp)

	return &generated.GetHealthResponse{
		Components: components,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: fmt.Sprintf("Retrieved health for %d nodes", len(components)),
		},
	}, nil
}

// getGPUHealth reports device-probe health from the node inventory
// record.
//
// It returns ZERO COMPONENTS on a machine with no GPUs and a clean probe
// — not a "none" component. `rune status` emits a line only for signals
// it actually gathered, so an absent component is an absent line, which
// is what keeps a GPU-less box's output unchanged. A present-but-empty
// component would render "GPUs: none", a feature announcing itself to
// someone who did not ask.
//
// The only instrument before this was a debug log line, and runed runs at
// info — so a driver that broke overnight stayed invisible until the next
// cast.
func (s *HealthService) getGPUHealth(ctx context.Context, _ *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	nodes, err := repos.NewNodeRepo(s.store).List(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list nodes: %v", err)
	}

	var components []*generated.ComponentHealth
	for _, node := range nodes {
		st, msg, ok := gpuProbeHealth(node)
		if !ok {
			continue
		}
		components = append(components, &generated.ComponentHealth{
			ComponentType: "gpu",
			Id:            node.ID,
			Name:          node.Name,
			Status:        st,
			Message:       msg,
			Timestamp:     time.Now().Format(time.RFC3339),
		})
	}

	return &generated.GetHealthResponse{
		Components: components,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: fmt.Sprintf("Retrieved GPU probe health for %d nodes", len(components)),
		},
	}, nil
}

// gpuProbeHealth summarises one node's probe. ok is false when the node
// has nothing to say — never probed, or probed cleanly and found no
// devices.
func gpuProbeHealth(node *types.Node) (generated.HealthStatus, string, bool) {
	if node.DeviceProbeError != "" {
		return generated.HealthStatus_HEALTH_STATUS_UNHEALTHY,
			"probe failed: " + node.DeviceProbeError, true
	}
	if node.DevicesProbedAt == nil || len(node.Devices) == 0 {
		return generated.HealthStatus_HEALTH_STATUS_HEALTHY, "", false
	}

	byProduct := map[string]int{}
	order := make([]string, 0, len(node.Devices))
	for _, d := range node.Devices {
		name := d.Product
		if name == "" {
			name = "GPU"
		}
		if _, seen := byProduct[name]; !seen {
			order = append(order, name)
		}
		byProduct[name]++
	}
	sort.Strings(order)

	parts := make([]string, 0, len(order))
	for _, name := range order {
		parts = append(parts, fmt.Sprintf("%d×%s", byProduct[name], name))
	}
	msg := strings.Join(parts, ", ")
	if node.DevicesProbedAt != nil {
		msg += ", probed " + shortAge(time.Since(*node.DevicesProbedAt)) + " ago"
	}
	return generated.HealthStatus_HEALTH_STATUS_HEALTHY, msg, true
}

// shortAge renders an elapsed duration the way `rune get` renders ages.
func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// getAPIServerHealth retrieves health for the API server.
func (s *HealthService) getAPIServerHealth(ctx context.Context, req *generated.GetHealthRequest) (*generated.GetHealthResponse, error) {
	// API server is always healthy if we're here to respond
	component := &generated.ComponentHealth{
		ComponentType: "api-server",
		Id:            "api-server",
		Name:          "api-server",
		Status:        generated.HealthStatus_HEALTH_STATUS_HEALTHY,
		Message:       "API server is operating normally",
		Timestamp:     time.Now().Format(time.RFC3339),
	}

	if req.IncludeChecks {
		checks := []*generated.HealthCheckResult{
			{
				Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_LIVENESS,
				Status:               generated.HealthStatus_HEALTH_STATUS_HEALTHY,
				Message:              "API server is responding to requests",
				Timestamp:            time.Now().Format(time.RFC3339),
				ConsecutiveSuccesses: 100,
				ConsecutiveFailures:  0,
			},
			{
				Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_READINESS,
				Status:               generated.HealthStatus_HEALTH_STATUS_HEALTHY,
				Message:              "API server is ready to process requests",
				Timestamp:            time.Now().Format(time.RFC3339),
				ConsecutiveSuccesses: 100,
				ConsecutiveFailures:  0,
			},
		}
		// Append capacity info if available, encoded in a structured string
		if s.hasCapacity {
			checks = append(checks, &generated.HealthCheckResult{
				Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_STARTUP,
				Status:               generated.HealthStatus_HEALTH_STATUS_HEALTHY,
				Message:              fmt.Sprintf("capacity cpu_cores=%.3f mem_bytes=%d", s.capacityCPU, s.capacityMem),
				Timestamp:            time.Now().Format(time.RFC3339),
				ConsecutiveSuccesses: 1,
				ConsecutiveFailures:  0,
			})
		}
		component.CheckResults = checks
	}

	return &generated.GetHealthResponse{
		Components: []*generated.ComponentHealth{component},
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: "API server is healthy",
		},
	}, nil
}

// computeServiceHealthFromInstances computes the health status of a service from its instances.
func (s *HealthService) computeServiceHealthFromInstances(ctx context.Context, serviceName, namespace string) (generated.HealthStatus, string) {
	// Get all instances for the service
	var instances []types.Instance
	err := s.store.List(ctx, types.ResourceTypeInstance, namespace, &instances)
	if err != nil {
		s.logger.Error("Failed to list instances", log.Err(err))
		return generated.HealthStatus_HEALTH_STATUS_UNKNOWN, "Failed to retrieve instance data"
	}

	// Count instances by status
	var totalInstances, runningInstances, failedInstances int
	for _, instance := range instances {
		if instance.ServiceName != serviceName {
			continue
		}

		totalInstances++
		switch instance.Status {
		case types.InstanceStatusRunning:
			runningInstances++
		case types.InstanceStatusFailed:
			failedInstances++
		}
	}

	// Determine overall health
	if totalInstances == 0 {
		return generated.HealthStatus_HEALTH_STATUS_UNKNOWN, "No instances found"
	}

	if runningInstances == totalInstances {
		return generated.HealthStatus_HEALTH_STATUS_HEALTHY, fmt.Sprintf("All %d instances are running", totalInstances)
	}

	if failedInstances == totalInstances {
		return generated.HealthStatus_HEALTH_STATUS_UNHEALTHY, fmt.Sprintf("All %d instances have failed", totalInstances)
	}

	if runningInstances > 0 {
		return generated.HealthStatus_HEALTH_STATUS_DEGRADED,
			fmt.Sprintf("%d/%d instances are running", runningInstances, totalInstances)
	}

	return generated.HealthStatus_HEALTH_STATUS_UNHEALTHY,
		fmt.Sprintf("No instances are running, %d/%d instances have failed", failedInstances, totalInstances)
}

// generateMockHealthCheckResults generates mock health check results for demonstration.
func generateMockHealthCheckResults() []*generated.HealthCheckResult {
	now := time.Now().Format(time.RFC3339)

	return []*generated.HealthCheckResult{
		{
			Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_LIVENESS,
			Status:               generated.HealthStatus_HEALTH_STATUS_HEALTHY,
			Message:              "Health check passed",
			Timestamp:            now,
			ConsecutiveSuccesses: 5,
			ConsecutiveFailures:  0,
		},
		{
			Type:                 generated.HealthCheckType_HEALTH_CHECK_TYPE_READINESS,
			Status:               generated.HealthStatus_HEALTH_STATUS_HEALTHY,
			Message:              "Ready to serve traffic",
			Timestamp:            now,
			ConsecutiveSuccesses: 3,
			ConsecutiveFailures:  0,
		},
	}
}

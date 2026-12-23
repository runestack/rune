package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Compile-time check that FakeOrchestrator implements Orchestrator interface
var _ Orchestrator = (*FakeOrchestrator)(nil)

// FakeOrchestrator provides a simple fake implementation for testing
// It implements the Orchestrator interface
type FakeOrchestrator struct {
	mu         sync.RWMutex
	scalingOps sync.Map // ns/id → types.ScalingOperation

	// Fake data
	services          map[string]*types.Service
	tombstoneOnDelete bool
	instances         map[string]*types.Instance

	// Exec-related fields for testing
	ExecStdout   []byte
	ExecStderr   []byte
	ExecExitCode int

	// Track calls for testing
	ExecInInstanceCalls []ExecInInstanceCall

	// Port-forward (RUNE-122)
	DialError    error
	DialCalls    []FakeDialCall
	LastDialPeer net.Conn

	// Lifecycle
	started bool
	stopped bool
}

// ExecInInstanceCall tracks ExecInInstance calls
type ExecInInstanceCall struct {
	// Ctx is the context the exec was started with; the stream keeps
	// using it for the whole session.
	Ctx        context.Context
	Namespace  string
	ServiceID  string
	InstanceID string
	Options    types.ExecOptions
	Stream     types.ExecStream
	Error      error
}

// NewFakeOrchestrator creates a new fake orchestrator for testing
func NewFakeOrchestrator() *FakeOrchestrator {
	return &FakeOrchestrator{
		services:  make(map[string]*types.Service),
		instances: make(map[string]*types.Instance),
	}
}

// AddService adds a service to the fake orchestrator
func (fo *FakeOrchestrator) AddService(service *types.Service) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	key := service.Namespace + "/" + service.Name
	fo.services[key] = service
}

// AddInstance adds an instance to the fake orchestrator
func (fo *FakeOrchestrator) AddInstance(instance *types.Instance) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	fo.instances[instance.ID] = instance
}

// GetInstanceByID implements Orchestrator interface
func (fo *FakeOrchestrator) GetInstanceByID(ctx context.Context, namespace, instanceID string) (*types.Instance, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	inst, ok := fo.instances[instanceID]
	if !ok {
		return nil, fmt.Errorf("resource %w", store.ErrNotFound)
	}
	return inst, nil
}

// ListDeletionOperations implements Orchestrator interface
func (fo *FakeOrchestrator) ListDeletionOperations(ctx context.Context, namespace string) ([]*types.DeletionOperation, error) {
	return nil, nil
}

// ListInstances implements Orchestrator interface
func (fo *FakeOrchestrator) ListInstances(ctx context.Context, namespace string) ([]*types.Instance, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	var out []*types.Instance
	for _, inst := range fo.instances {
		if namespace == "" || namespace == "*" || inst.Namespace == namespace {
			out = append(out, inst)
		}
	}
	return out, nil
}

// ListRunningInstances implements Orchestrator interface
func (fo *FakeOrchestrator) ListRunningInstances(ctx context.Context, namespace string) ([]*types.Instance, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	var out []*types.Instance
	for _, inst := range fo.instances {
		if (namespace == "" || namespace == "*" || inst.Namespace == namespace) && inst.Status == types.InstanceStatusRunning {
			out = append(out, inst)
		}
	}
	return out, nil
}

// WatchServices implements Orchestrator interface
func (fo *FakeOrchestrator) WatchServices(ctx context.Context, namespace string) (<-chan store.WatchEvent, error) {
	return nil, nil
}

// Start implements Orchestrator interface
func (fo *FakeOrchestrator) Start(ctx context.Context) error {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	fo.started = true
	return nil
}

// Stop implements Orchestrator interface
func (fo *FakeOrchestrator) Stop() error {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	fo.stopped = true
	return nil
}

// CreateService implements Orchestrator interface
func (fo *FakeOrchestrator) CreateService(ctx context.Context, service *types.Service) error {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	key := service.Namespace + "/" + service.Name
	// Mirror the real orchestrator's generation seeding, or tests reach states
	// that cannot occur in production and pass for the wrong reason.
	if service.Metadata == nil {
		service.Metadata = &types.ServiceMetadata{}
	}
	if service.Metadata.Generation == 0 {
		service.Metadata.Generation = 1
	}
	if service.Metadata.TemplateGeneration == 0 {
		service.Metadata.TemplateGeneration = service.Metadata.Generation
	}
	if service.Metadata.LastNonZeroScale == 0 && service.Scale > 0 {
		service.Metadata.LastNonZeroScale = service.Scale
	}
	fo.services[key] = service
	return nil
}

// UpdateServiceFunc mutates the stored service under the fake's lock. One pass:
// the interface's retry-on-conflict contract is a no-op with a single writer.
func (fo *FakeOrchestrator) UpdateServiceFunc(ctx context.Context, namespace, name string, mutate func(*types.Service) error) error {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	key := namespace + "/" + name
	stored, ok := fo.services[key]
	if !ok {
		return fmt.Errorf("%w: %s", ErrServiceNotFound, key)
	}
	fresh := *stored
	if fresh.Metadata != nil {
		md := *fresh.Metadata
		fresh.Metadata = &md
	}
	if err := mutate(&fresh); err != nil {
		return err
	}
	fo.services[key] = &fresh
	return nil
}

// ScaleService updates the scale of a service in the fake orchestrator
func (fo *FakeOrchestrator) ScaleService(ctx context.Context, namespace, name string, scale int) error {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	key := namespace + "/" + name
	svc, ok := fo.services[key]
	if !ok {
		return fmt.Errorf("resource %w", store.ErrNotFound)
	}
	svc.Scale = scale
	return nil
}

// UpdateService implements Orchestrator interface
func (fo *FakeOrchestrator) UpdateService(ctx context.Context, desired *types.Service, merge func(stored, next *types.Service) error) error {
	return fo.UpdateServiceFunc(ctx, desired.Namespace, desired.Name, replaceWith(desired, merge))
}

// TombstoneOnDelete makes DeleteService stamp a deletion timestamp and
// finalizers and keep the record, as the real controller does, instead of
// removing it outright. Off by default: with no reconciler to pop the
// finalizers the record would never go away, which most callers do not want.
// Turn it on to exercise the window between a delete being accepted and the
// teardown finishing — the state a concurrent writer actually meets.
func (fo *FakeOrchestrator) TombstoneOnDelete(on bool) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	fo.tombstoneOnDelete = on
}

// DeleteService implements Orchestrator interface
func (fo *FakeOrchestrator) DeleteService(ctx context.Context, request *types.DeletionRequest) (*types.DeletionResponse, error) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	key := request.Namespace + "/" + request.Name
	if svc, ok := fo.services[key]; ok && fo.tombstoneOnDelete {
		if svc.Metadata != nil && svc.Metadata.DeletionTimestamp != nil {
			return &types.DeletionResponse{
				DeletionID:      "fake-deletion-" + request.Name,
				Status:          "in_progress",
				AlreadyDeleting: true,
			}, nil
		}
		now := time.Now()
		if svc.Metadata == nil {
			svc.Metadata = &types.ServiceMetadata{}
		}
		svc.Metadata.DeletionTimestamp = &now
		svc.Metadata.Finalizers = []types.FinalizerType{types.FinalizerTypeInstanceCleanup}
		svc.Status = types.ServiceStatusDeleted
		return &types.DeletionResponse{
			DeletionID: "fake-deletion-" + request.Name,
			Status:     "in_progress",
		}, nil
	}
	delete(fo.services, key)
	return &types.DeletionResponse{
		DeletionID: "fake-deletion-" + request.Name,
		Status:     "pending",
	}, nil
}

// GetService implements Orchestrator interface
func (fo *FakeOrchestrator) GetService(ctx context.Context, namespace, name string) (*types.Service, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	key := namespace + "/" + name
	service, exists := fo.services[key]
	if !exists {
		return nil, fmt.Errorf("resource %w", store.ErrNotFound)
	}
	return service, nil
}

// ListServices implements Orchestrator interface
func (fo *FakeOrchestrator) ListServices(ctx context.Context, namespace string) ([]*types.Service, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	var services []*types.Service
	for _, service := range fo.services {
		// Support all-namespaces queries when namespace is empty or "*"
		if namespace == "" || namespace == "*" || service.Namespace == namespace {
			services = append(services, service)
		}
	}
	return services, nil
}

// GetInstanceStatus implements Orchestrator interface
func (fo *FakeOrchestrator) GetInstanceStatus(ctx context.Context, namespace, instanceID string) (*types.InstanceStatusInfo, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	instance, exists := fo.instances[instanceID]
	if !exists {
		return nil, fmt.Errorf("resource %w", store.ErrNotFound)
	}
	return &types.InstanceStatusInfo{
		Status:        instance.Status,
		StatusMessage: "Instance status from fake orchestrator",
		InstanceID:    instance.ID,
		NodeID:        instance.NodeID,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}, nil
}

// GetServiceLogs implements Orchestrator interface
func (fo *FakeOrchestrator) GetServiceLogs(ctx context.Context, namespace, name string, opts types.LogOptions) (io.ReadCloser, error) {
	return &fakeLogReader{data: []byte("fake service logs")}, nil
}

// GetInstanceLogs implements Orchestrator interface
func (fo *FakeOrchestrator) GetInstanceLogs(ctx context.Context, namespace, instanceID string, options types.LogOptions) (io.ReadCloser, error) {
	return &fakeLogReader{data: []byte("fake logs")}, nil
}

// fakeLogReader implements io.ReadCloser for logs
type fakeLogReader struct {
	data   []byte
	pos    int
	closed bool
}

func (flr *fakeLogReader) Read(p []byte) (n int, err error) {
	if flr.closed {
		return 0, io.EOF
	}
	if flr.pos >= len(flr.data) {
		return 0, io.EOF
	}
	n = copy(p, flr.data[flr.pos:])
	flr.pos += n
	return n, nil
}

func (flr *fakeLogReader) Close() error {
	flr.closed = true
	return nil
}

// ExecInInstance implements Orchestrator interface
func (fo *FakeOrchestrator) ExecInInstance(ctx context.Context, namespace, instanceID string, options types.ExecOptions) (types.ExecStream, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()

	// Create a fake exec stream
	stream := &fakeExecStream{
		stdout:   fo.ExecStdout,
		stderr:   fo.ExecStderr,
		exitCode: fo.ExecExitCode,
	}

	call := ExecInInstanceCall{
		Ctx:        ctx,
		Namespace:  namespace,
		InstanceID: instanceID,
		Options:    options,
		Stream:     stream,
		Error:      nil,
	}
	fo.ExecInInstanceCalls = append(fo.ExecInInstanceCalls, call)

	return stream, nil
}

// DebugInInstance implements Orchestrator interface. For the fake, we just
// return the same stream shape as ExecInInstance — production tests cover
// the real sidecar lifecycle in pkg/runner/docker.
func (fo *FakeOrchestrator) DebugInInstance(ctx context.Context, namespace, instanceID string, options types.ExecOptions) (types.ExecStream, error) {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	stream := &fakeExecStream{
		stdout:   fo.ExecStdout,
		stderr:   fo.ExecStderr,
		exitCode: fo.ExecExitCode,
	}
	return stream, nil
}

// ExecInService implements the old orchestrator interface for compatibility
func (fo *FakeOrchestrator) ExecInService(ctx context.Context, namespace, serviceName string, options types.ExecOptions) (types.ExecStream, error) {
	// For fake implementation, just return the same stream as ExecInInstance
	stream := &fakeExecStream{
		stdout:   fo.ExecStdout,
		stderr:   fo.ExecStderr,
		exitCode: fo.ExecExitCode,
	}
	return stream, nil
}

// DialInInstance returns a net.Pipe(); the peer end is stashed on the
// fake so tests can read/write the "remote" side.
func (fo *FakeOrchestrator) DialInInstance(ctx context.Context, namespace, instanceID string, port uint32) (net.Conn, *types.Instance, error) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	if fo.DialError != nil {
		return nil, nil, fo.DialError
	}
	local, remote := net.Pipe()
	fo.LastDialPeer = remote
	fo.DialCalls = append(fo.DialCalls, FakeDialCall{Namespace: namespace, InstanceID: instanceID, Port: port})
	inst := &types.Instance{ID: instanceID, Namespace: namespace, Status: types.InstanceStatusRunning}
	return local, inst, nil
}

// DialInService is identical to DialInInstance for the fake, with a
// synthetic instance name derived from the service.
func (fo *FakeOrchestrator) DialInService(ctx context.Context, namespace, serviceName string, port uint32) (net.Conn, *types.Instance, error) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	if fo.DialError != nil {
		return nil, nil, fo.DialError
	}
	local, remote := net.Pipe()
	fo.LastDialPeer = remote
	fo.DialCalls = append(fo.DialCalls, FakeDialCall{Namespace: namespace, ServiceName: serviceName, Port: port})
	inst := &types.Instance{ID: serviceName + "-0", ServiceName: serviceName, Namespace: namespace, Status: types.InstanceStatusRunning}
	return local, inst, nil
}

// GetLastDialPeer returns the remote end of the net.Pipe stashed by
// the most recent DialIn{Instance,Service} call, or nil if none has
// happened yet. Locked accessor — safe to poll from a test goroutine.
func (fo *FakeOrchestrator) GetLastDialPeer() net.Conn {
	fo.mu.RLock()
	defer fo.mu.RUnlock()
	return fo.LastDialPeer
}

// FakeDialCall records a DialInInstance/DialInService call.
type FakeDialCall struct {
	Namespace   string
	InstanceID  string
	ServiceName string
	Port        uint32
}

// GetDeletionStatus implements the old orchestrator interface for compatibility
func (fo *FakeOrchestrator) GetDeletionStatus(ctx context.Context, namespace, deletionID string) (*types.DeletionOperation, error) {
	return &types.DeletionOperation{
		ID:          deletionID,
		Namespace:   namespace,
		ServiceName: "test-service",
		Status:      "completed",
		StartTime:   time.Now(),
	}, nil
}

// GetServiceStatus reports the stored status, standing in for a reconciler that
// has already run: Pending reads back Running. Anything else is
// returned as stored, so a caller polling for readiness can be given a Failed.
func (fo *FakeOrchestrator) GetServiceStatus(ctx context.Context, namespace, serviceName string) (*types.ServiceStatusInfo, error) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	svc, ok := fo.services[namespace+"/"+serviceName]
	if !ok {
		return nil, fmt.Errorf("service %s/%s not found", namespace, serviceName)
	}
	st := svc.Status
	if st == types.ServiceStatusPending {
		st = types.ServiceStatusRunning
	}
	info := &types.ServiceStatusInfo{Status: st, DesiredInstances: svc.Scale}
	if svc.Metadata != nil {
		info.Generation = svc.Metadata.Generation
		info.ObservedGeneration = svc.Metadata.ObservedGeneration
		if svc.Status == types.ServiceStatusPending {
			info.ObservedGeneration = info.Generation
		}
	}
	return info, nil
}

// RestartService implements the old orchestrator interface for compatibility
func (fo *FakeOrchestrator) RestartService(ctx context.Context, namespace, serviceName string) (int64, int, error) {
	return 1, 1, nil
}

// StopService implements the old orchestrator interface for compatibility
func (fo *FakeOrchestrator) StopService(ctx context.Context, namespace, serviceName string) error {
	return nil
}

// RestartInstance implements Orchestrator interface
func (fo *FakeOrchestrator) RestartInstance(ctx context.Context, namespace, instanceID string) error {
	return nil
}

// StopInstance implements Orchestrator interface
func (fo *FakeOrchestrator) StopInstance(ctx context.Context, namespace, instanceID string) error {
	return nil
}

// CreateScalingOperation implements Orchestrator interface
func (fo *FakeOrchestrator) CreateScalingOperation(ctx context.Context, service *types.Service, params types.ScalingOperationParams) error {
	// For fake implementation, immediately apply the target scale
	fo.mu.Lock()
	defer fo.mu.Unlock()
	key := service.Namespace + "/" + service.Name
	if svc, ok := fo.services[key]; ok {
		svc.Scale = params.TargetScale
		// Update pointer passed in as well to reflect change in response
		service.Scale = params.TargetScale
	}
	if params.ID != "" {
		fo.SetScalingOperation(&types.ScalingOperation{ID: params.ID, Namespace: service.Namespace,
			ServiceName: service.Name, TargetScale: params.TargetScale, Status: types.ScalingOperationStatusCompleted})
	}
	return nil
}

// SetScalingOperation stores op for GetScalingOperation.
func (fo *FakeOrchestrator) SetScalingOperation(op *types.ScalingOperation) {
	fo.scalingOps.Store(op.Namespace+"/"+op.ID, *op)
}

// GetScalingOperation implements Orchestrator interface
func (fo *FakeOrchestrator) GetScalingOperation(ctx context.Context, namespace, id string) (*types.ScalingOperation, error) {
	v, ok := fo.scalingOps.Load(namespace + "/" + id)
	if !ok {
		return nil, fmt.Errorf("scaling operation %s/%s %w", namespace, id, store.ErrNotFound)
	}
	op := v.(types.ScalingOperation)
	return &op, nil
}

// GetActiveScalingOperation implements Orchestrator interface
func (fo *FakeOrchestrator) GetActiveScalingOperation(ctx context.Context, namespace, serviceName string) (*types.ScalingOperation, error) {
	// For fake implementation, return nil (no active operation)
	return nil, nil
}

// SetEndpointPublisher implements Orchestrator interface; no-op for the fake.
func (fo *FakeOrchestrator) SetEndpointPublisher(_ wiring.EndpointPublisher, _ string) {}

func (fo *FakeOrchestrator) BindsVolumes() bool { return false }

// SetMountResolver implements Orchestrator interface; no-op for the fake.
func (fo *FakeOrchestrator) SetMountResolver(_ wiring.MountResolver) {}

// fakeExecStream implements types.ExecStream for testing
type fakeExecStream struct {
	stdout   []byte
	stderr   []byte
	exitCode int
	closed   bool
}

func (fes *fakeExecStream) Read(p []byte) (n int, err error) {
	if fes.closed || len(fes.stdout) == 0 {
		return 0, io.EOF
	}
	n = copy(p, fes.stdout)
	fes.stdout = fes.stdout[n:]
	return n, nil
}

func (fes *fakeExecStream) Write(p []byte) (n int, err error) {
	if fes.closed {
		return 0, errors.New("stream closed")
	}
	return len(p), nil
}

func (fes *fakeExecStream) Close() error {
	fes.closed = true
	return nil
}

func (fes *fakeExecStream) ExitCode() (int, error) {
	return fes.exitCode, nil
}

func (fes *fakeExecStream) ResizeTerminal(width, height uint32) error {
	return nil
}

func (fes *fakeExecStream) Signal(signal string) error {
	return nil
}

func (fes *fakeExecStream) Stderr() io.Reader {
	return &fakeStderrReader{data: fes.stderr}
}

// fakeStderrReader implements io.Reader for stderr
type fakeStderrReader struct {
	data []byte
	pos  int
}

func (fsr *fakeStderrReader) Read(p []byte) (n int, err error) {
	if fsr.pos >= len(fsr.data) {
		return 0, io.EOF
	}
	n = copy(p, fsr.data[fsr.pos:])
	fsr.pos += n
	return n, nil
}

// SetAdmission implements Orchestrator interface; the fake never gates.
func (fo *FakeOrchestrator) SetAdmission(_ *authz.Gate) {}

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
	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/orchestrator/scaling"
	"github.com/runestack/rune/pkg/orchestrator/service"
	"github.com/runestack/rune/pkg/orchestrator/volume"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/storage/driverparams"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Orchestrator interface - main entry point (simplified)
type Orchestrator interface {
	// Lifecycle
	Start(ctx context.Context) error
	Stop() error

	// Service operations
	CreateService(ctx context.Context, service *types.Service) error

	// UpdateService writes desired over the stored service of the same name in
	// one transaction. merge carries what desired does not own from stored onto
	// next, a copy of desired; it runs under UpdateServiceFunc's rules for
	// mutate. Returns ErrServiceBeingDeleted for a service being deleted.
	UpdateService(ctx context.Context, desired *types.Service, merge func(stored, next *types.Service) error) error

	// UpdateServiceFunc reads the stored service, runs mutate on it and writes
	// it back atomically. Anything whose result depends on what was read — a
	// counter derived from the stored value, a guard on a field — must use this
	// rather than GetService followed by a write, which silently discards
	// whatever another writer changed in between. mutate may run more than once,
	// on a target re-read each time, and must not call back into the store.
	// Returns ErrServiceNotFound, and only that, when the service is absent.
	UpdateServiceFunc(ctx context.Context, namespace, name string, mutate func(stored *types.Service) error) error
	DeleteService(ctx context.Context, request *types.DeletionRequest) (*types.DeletionResponse, error)
	GetService(ctx context.Context, namespace, name string) (*types.Service, error)
	ListServices(ctx context.Context, namespace string) ([]*types.Service, error)

	// Status and monitoring
	GetServiceStatus(ctx context.Context, namespace, name string) (*types.ServiceStatusInfo, error)
	GetInstanceStatus(ctx context.Context, namespace, instanceID string) (*types.InstanceStatusInfo, error)

	// Logs
	GetServiceLogs(ctx context.Context, namespace, name string, opts types.LogOptions) (io.ReadCloser, error)
	GetInstanceLogs(ctx context.Context, namespace, instanceID string, opts types.LogOptions) (io.ReadCloser, error)

	// Execution
	ExecInService(ctx context.Context, namespace, serviceName string, options types.ExecOptions) (types.ExecStream, error)
	ExecInInstance(ctx context.Context, namespace, instanceID string, options types.ExecOptions) (types.ExecStream, error)
	// DebugInInstance spawns an ephemeral inspection sidecar from a
	// Failed instance's template (image, env, mounts) with the
	// entrypoint overridden to `sleep infinity`, then execs the user's
	// command inside it. Cleanup happens on ExecStream.Close.
	DebugInInstance(ctx context.Context, namespace, instanceID string, options types.ExecOptions) (types.ExecStream, error)

	// Port-forward (RUNE-122)
	DialInService(ctx context.Context, namespace, serviceName string, port uint32) (net.Conn, *types.Instance, error)
	DialInInstance(ctx context.Context, namespace, instanceID string, port uint32) (net.Conn, *types.Instance, error)

	// Lifecycle operations
	GetInstanceByID(ctx context.Context, namespace, instanceID string) (*types.Instance, error)
	RestartService(ctx context.Context, namespace, serviceName string) (templateGeneration int64, scale int, err error)
	RestartInstance(ctx context.Context, namespace, instanceID string) error
	StopService(ctx context.Context, namespace, serviceName string) error
	StopInstance(ctx context.Context, namespace, instanceID string) error

	// Deletion operations
	GetDeletionStatus(ctx context.Context, namespace, name string) (*types.DeletionOperation, error)
	ListDeletionOperations(ctx context.Context, namespace string) ([]*types.DeletionOperation, error)

	// Watch operations
	WatchServices(ctx context.Context, namespace string) (<-chan store.WatchEvent, error)

	// Instance operations
	ListInstances(ctx context.Context, namespace string) ([]*types.Instance, error)
	ListRunningInstances(ctx context.Context, namespace string) ([]*types.Instance, error)

	// Scaling operations
	CreateScalingOperation(ctx context.Context, service *types.Service, params types.ScalingOperationParams) error
	GetActiveScalingOperation(ctx context.Context, namespace, serviceName string) (*types.ScalingOperation, error)
	GetScalingOperation(ctx context.Context, namespace, id string) (*types.ScalingOperation, error)

	// SetEndpointPublisher wires the networking data plane (RUNE-063).
	// Optional; nil-safe. LATE-BOUND: runed calls this on a live
	// orchestrator after agent identity exists — safe while reconciles
	// run (the instance controller swaps the pair atomically).
	SetEndpointPublisher(publisher wiring.EndpointPublisher, nodeID string)

	// BindsVolumes reports whether instance creates bind the volumes they
	// mount to this node, which they do once SetEndpointPublisher has
	// given them a node identity.
	BindsVolumes() bool

	// SetMountResolver wires the agent-side volumes Subsystem (RUNE-069)
	// into the instance controller. Optional; nil-safe. LATE-BOUND: a
	// not-ready stub is wired at construction and runed swaps in the
	// real subsystem on a live orchestrator after start.
	SetMountResolver(resolver wiring.MountResolver)

	// SetAdmission installs the payload-admission gate applied to
	// CreateService/UpdateService. Optional; a nil gate disables
	// admission. Wired by the API server when authentication is on.
	SetAdmission(gate *authz.Gate)
}

// instanceOps is the slice of the instance controller the orchestrator
// facade delegates to (RUNE-311 Phase 3). The consumer owns the
// interface; *instancectl.Controller satisfies it.
type instanceOps interface {
	GetInstanceByID(ctx context.Context, namespace, instanceID string) (*types.Instance, error)
	ListInstances(ctx context.Context, namespace string) ([]*types.Instance, error)
	ListRunningInstances(ctx context.Context, namespace string) ([]*types.Instance, error)
	GetInstanceLogs(ctx context.Context, instance *types.Instance, opts types.LogOptions) (io.ReadCloser, error)
	Exec(ctx context.Context, instance *types.Instance, options types.ExecOptions) (types.ExecStream, error)
	ExecDebug(ctx context.Context, instance *types.Instance, options types.ExecOptions) (types.ExecStream, error)
	Dial(ctx context.Context, instance *types.Instance, port uint32) (net.Conn, error)
	RestartInstance(ctx context.Context, instance *types.Instance, reason instancectl.RestartReason) error
	StopInstance(ctx context.Context, instance *types.Instance) error
	SetEndpointPublisher(publisher wiring.EndpointPublisher, nodeID string)
	BindsVolumes() bool
	SetMountResolver(resolver wiring.MountResolver)
}

// orchestrator implements the Orchestrator interface
type orchestrator struct {
	// Core dependencies
	store  store.Store
	logger log.Logger

	// Controllers
	serviceController  service.Controller
	instanceController instanceOps
	healthController   health.Controller
	scalingController  scaling.Controller
	volumeController   volume.Controller
	snapshotController volume.SnapshotController

	// Runner manager for executing commands
	runnerManager manager.IRunnerManager

	// Admission gate for payload-shaped authorization (e.g. the
	// services.privileged verb) — may this CALLER ask for this? Nil
	// means no enforcement: the shape used by in-process tests and by
	// servers with auth disabled. See SetAdmission.
	//
	// Not to be confused with GPU capacity admission
	// (pkg/orchestrator/gpu), which asks whether the HARDWARE can hold
	// it. Both refuse a cast and both are reached from CreateService, so
	// the axis is worth stating: this one is about the subject, that one
	// about the device.
	admission *authz.Gate

	// Context for background operations
	ctx    context.Context
	cancel context.CancelFunc

	// WaitGroup for goroutines
	wg sync.WaitGroup

	// State tracking
	started bool
	mu      sync.RWMutex
}

// OrchestratorOptions contains configuration for creating an orchestrator
type OrchestratorOptions struct {
	Store         store.Store
	Logger        log.Logger
	RunnerManager manager.IRunnerManager
	WorkerCount   int
	EnableMetrics bool

	// StorageDriverConfigs is the per-driver configuration block parsed from
	// the runefile [storage] table. Key is the driver name as registered in
	// pkg/storage/driver (e.g. "local", "local-host"); value is the opaque
	// configuration map handed to the driver factory. Optional; nil-safe.
	StorageDriverConfigs map[string]map[string]any

	// DefaultStorageClass mirrors the runefile [storage].defaultStorageClass
	// knob. *string so the empty-string case ("no cluster default") is
	// distinguishable from "unset — keep built-in default".
	DefaultStorageClass *string

	// StoragePreserveOnDelete mirrors the runefile [storage].preserveOnDelete
	// knob. When true, the volume controller demotes ReclaimPolicy:delete
	// to retain for volumes provisioned by the in-tree "local" driver.
	StoragePreserveOnDelete bool

	// StorageSecretLookup resolves `secret:...` references inside
	// StorageClass / Volume parameter maps before the storage drivers
	// see them. Wired by cmd/runed against the store-backed SecretRepo.
	// Nil disables resolution; secret-ref-shaped values then fail the
	// containing operation with a clear error. See RUNE-200 PR 3 and
	// pkg/storage/driverparams.
	StorageSecretLookup driverparams.SecretLookup

	// InitialMountResolver, if set, is installed on the InstanceController
	// before the orchestrator's first reconcile tick. cmd/runed passes a
	// never-ready stub here so the period between orchestrator start and
	// the agent-side volumes Subsystem registering its real resolver is
	// treated as "transient — retry" rather than falling back to using
	// Volume.Handle as the bind source (which would be a UUID for cloud
	// drivers). Without this option set, the controller starts with no
	// resolver and uses the dev/test Handle-fallback path — correct for
	// in-process tests, wrong for production where the agent is racing
	// to come up.
	InitialMountResolver wiring.MountResolver

	// NodeID is this machine's identity (agent.Identity().NodeID). The
	// instance controller stamps it onto every instance it creates, so
	// Instance.NodeID, Volume.BoundNode and the observability stream
	// label all name the same node. Empty leaves
	// types.LocalNodeIDFallback in place, which is what in-process tests
	// want.
	NodeID string

	// EventLog is the persisted event log (RUNE-126 Phase 2). When set,
	// the instance and volume controllers emit status-transition events
	// for `rune describe`. Nil disables emission; controllers and tests
	// keep working unchanged.
	EventLog events.EventLog
}

// NewDefaultOrchestrator creates a new orchestrator with default options
func NewDefaultOrchestrator(store store.Store, logger log.Logger, runnerManager manager.IRunnerManager) (Orchestrator, error) {
	return NewOrchestrator(OrchestratorOptions{
		Store:         store,
		Logger:        logger,
		RunnerManager: runnerManager,
		WorkerCount:   10,
		EnableMetrics: true,
	})
}

// NewOrchestrator creates a new orchestrator
func NewOrchestrator(options OrchestratorOptions) (Orchestrator, error) {
	if options.Store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if options.Logger == nil {
		return nil, fmt.Errorf("logger is required")
	}
	if options.RunnerManager == nil {
		return nil, fmt.Errorf("runner manager is required")
	}

	// Set defaults
	if options.WorkerCount <= 0 {
		options.WorkerCount = 10
	}

	// Create controllers first (needed for finalizer system). The event
	// log is a construction-time dependency (RUNE-311 Phase 3); the
	// endpoint publisher and mount resolver stay late-bound setters.
	var icOpts []instancectl.Option
	if options.EventLog != nil {
		icOpts = append(icOpts, instancectl.WithEventLog(options.EventLog))
	}
	if options.NodeID != "" {
		icOpts = append(icOpts, instancectl.WithNodeID(options.NodeID))
	}
	instanceController := instancectl.NewController(
		options.Store,
		options.RunnerManager,
		options.Logger,
		icOpts...,
	)
	if options.InitialMountResolver != nil {
		instanceController.SetMountResolver(options.InitialMountResolver)
	}

	healthController := health.NewController(
		options.Logger,
		options.Store,
		options.RunnerManager,
		instanceController,
	)

	scalingController := scaling.NewController(
		options.Store,
		options.Logger,
	)

	serviceController, err := service.NewController(
		options.Store,
		instanceController,
		healthController,
		options.Logger,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create service controller: %w", err)
	}

	// VolumeController owns the Volume CRUD reconciliation loop
	// (provision/reclaim via the storage driver registry).
	volumeController, err := volume.NewController(volume.Options{
		Store:               options.Store,
		Logger:              options.Logger,
		DriverConfigs:       options.StorageDriverConfigs,
		SecretLookup:        options.StorageSecretLookup,
		DefaultStorageClass: options.DefaultStorageClass,
		PreserveOnDelete:    options.StoragePreserveOnDelete,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create volume controller: %w", err)
	}

	// Wire the persisted event log (RUNE-126 Phase 2) into the
	// controllers that emit status-transition events. Nil-safe.
	if options.EventLog != nil {
		volumeController.SetEventLog(options.EventLog)
		// The reconciler records the update lifecycle (RUNE-042). Without
		// this there is no after-the-fact record of what a rolling update
		// did: Service.Update is cleared the moment it converges.
		serviceController.SetEventLog(options.EventLog)
	}

	// SnapshotController owns the Snapshot CRUD reconciliation loop.
	snapshotController, err := volume.NewSnapshotController(volume.SnapshotOptions{
		Store:         options.Store,
		Logger:        options.Logger,
		DriverConfigs: options.StorageDriverConfigs,
		SecretLookup:  options.StorageSecretLookup,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create snapshot controller: %w", err)
	}

	return &orchestrator{
		store:              options.Store,
		logger:             options.Logger.WithComponent("orchestrator"),
		serviceController:  serviceController,
		instanceController: instanceController,
		healthController:   healthController,
		scalingController:  scalingController,
		volumeController:   volumeController,
		snapshotController: snapshotController,
		runnerManager:      options.RunnerManager,
	}, nil
}

// Start starts the orchestrator and all its components
func (o *orchestrator) Start(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.started {
		return fmt.Errorf("orchestrator is already started")
	}

	o.logger.Info("Starting orchestrator")

	// Create context for background operations
	o.ctx, o.cancel = context.WithCancel(ctx)

	// Health controller must be up before the service controller's first
	// reconcile tick — otherwise AddInstance spawns a monitor goroutine
	// while c.ctx is still nil, the goroutine exits immediately, and
	// later AddInstance calls see "already monitored" and never restart
	// it, leaving instances wedged in Starting forever.
	if err := o.healthController.Start(o.ctx); err != nil {
		return fmt.Errorf("failed to start health controller: %w", err)
	}

	if err := o.serviceController.Start(o.ctx); err != nil {
		return fmt.Errorf("failed to start service controller: %w", err)
	}

	// Start scaling controller
	if err := o.scalingController.Start(o.ctx); err != nil {
		return fmt.Errorf("failed to start scaling controller: %w", err)
	}

	// Start volume controller
	if err := o.volumeController.Start(o.ctx); err != nil {
		return fmt.Errorf("failed to start volume controller: %w", err)
	}

	// Start snapshot controller
	if err := o.snapshotController.Start(o.ctx); err != nil {
		return fmt.Errorf("failed to start snapshot controller: %w", err)
	}

	o.started = true
	o.logger.Info("Orchestrator started successfully")
	return nil
}

// Stop stops the orchestrator and all its components
func (o *orchestrator) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if !o.started {
		return nil
	}

	o.logger.Info("Stopping orchestrator")

	// Cancel context to stop all background operations
	if o.cancel != nil {
		o.cancel()
	}

	// Stop controllers
	if err := o.serviceController.Stop(); err != nil {
		o.logger.Error("Failed to stop service controller", log.Err(err))
	}

	// Stop health controller
	if err := o.healthController.Stop(); err != nil {
		o.logger.Error("Failed to stop health controller", log.Err(err))
	}

	// Stop scaling controller
	o.scalingController.Stop()

	// Stop volume controller
	if err := o.volumeController.Stop(); err != nil {
		o.logger.Error("Failed to stop volume controller", log.Err(err))
	}

	// Stop snapshot controller
	if err := o.snapshotController.Stop(); err != nil {
		o.logger.Error("Failed to stop snapshot controller", log.Err(err))
	}

	// Wait for all goroutines to finish
	o.wg.Wait()

	o.started = false
	o.logger.Info("Orchestrator stopped successfully")
	return nil
}

// Service operations

func (o *orchestrator) CreateService(ctx context.Context, service *types.Service) error {
	o.logger.Info("Creating service",
		log.Str("name", service.Name),
		log.Str("namespace", service.Namespace))

	// Admission runs here rather than in the API layer because this is
	// the choke point BOTH entry points share: ServiceService/CreateService
	// and the release applier (rune cast), which calls in-process and so
	// never touches a gRPC interceptor.
	if err := o.admission.AdmitService(ctx, service); err != nil {
		return err
	}

	// Seed metadata defaults at the single choke point every create path
	// funnels through (API CreateService pre-fills these; cast/releasectl does
	// not — its services used to land with Generation 0, no
	// TemplateGeneration, and no LastNonZeroScale, which broke the
	// restart-a-stopped-service restore). Guarded assignments so callers that
	// set explicit values win.
	if service.Metadata == nil {
		service.Metadata = &types.ServiceMetadata{}
	}
	now := time.Now()
	if service.Metadata.CreatedAt.IsZero() {
		service.Metadata.CreatedAt = now
	}
	service.Metadata.UpdatedAt = now
	if service.Metadata.Generation == 0 {
		service.Metadata.Generation = 1
	}
	if service.Metadata.TemplateGeneration == 0 {
		service.Metadata.TemplateGeneration = service.Metadata.Generation
	}
	if service.Metadata.LastNonZeroScale == 0 && service.Scale > 0 {
		service.Metadata.LastNonZeroScale = service.Scale
	}

	// Store the service - service controller watcher will pick this up
	if err := o.store.Create(ctx, types.ResourceTypeService, service.Namespace, service.Name, service); err != nil {
		return fmt.Errorf("failed to create service in store: %w", err)
	}

	o.logger.Info("Service created successfully",
		log.Str("name", service.Name),
		log.Str("namespace", service.Namespace))
	return nil
}

func (o *orchestrator) UpdateServiceFunc(ctx context.Context, namespace, name string, mutate func(*types.Service) error) error {
	var fresh types.Service
	// Wrapped so a caller's own error is never mistaken for absence, even one
	// that wraps store.ErrNotFound: callers answer "no such service" by
	// creating one.
	err := o.store.UpdateFunc(ctx, types.ResourceTypeService, namespace, name, &fresh, func() error {
		if err := mutate(&fresh); err != nil {
			return mutateRejected{err}
		}
		return nil
	})
	var rejected mutateRejected
	if errors.As(err, &rejected) {
		return rejected.err
	}
	if err != nil && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %s/%s", ErrServiceNotFound, namespace, name)
	}
	return err
}

// ErrServiceNotFound reports that a service does not exist. Callers branch on
// this to tell "absent" from "the update was rejected", so it must never stand
// in for anything else.
var ErrServiceNotFound = errors.New("service not found")

// ErrServiceBeingDeleted refuses an update to a service marked for deletion.
// Writing over it would cancel the delete, or have the dataplane serve a
// service that is about to go.
var ErrServiceBeingDeleted = errors.New("service is being deleted")

type mutateRejected struct{ err error }

func (e mutateRejected) Error() string { return e.err.Error() }
func (e mutateRejected) Unwrap() error { return e.err }

func (o *orchestrator) UpdateService(ctx context.Context, desired *types.Service, merge func(stored, next *types.Service) error) error {
	o.logger.Info("Updating service",
		log.Str("name", desired.Name),
		log.Str("namespace", desired.Namespace))

	// See CreateService: the shared choke point, not the interceptor table.
	if err := o.admission.AdmitService(ctx, desired); err != nil {
		return err
	}

	// The service controller's watcher picks the write up.
	if err := o.UpdateServiceFunc(ctx, desired.Namespace, desired.Name, replaceWith(desired, merge)); err != nil {
		return err
	}

	o.logger.Info("Service updated successfully",
		log.Str("name", desired.Name),
		log.Str("namespace", desired.Namespace))
	return nil
}

// replaceWith is UpdateService's mutation: refuse a service being deleted,
// otherwise replace it with desired as merge completes it.
func replaceWith(desired *types.Service, merge func(stored, next *types.Service) error) func(*types.Service) error {
	return func(stored *types.Service) error {
		if stored.Metadata != nil && stored.Metadata.DeletionTimestamp != nil {
			return fmt.Errorf("%w: %s/%s", ErrServiceBeingDeleted, stored.Namespace, stored.Name)
		}
		next := *desired
		if err := merge(stored, &next); err != nil {
			return err
		}
		*stored = next
		return nil
	}
}

func (o *orchestrator) DeleteService(ctx context.Context, request *types.DeletionRequest) (*types.DeletionResponse, error) {
	// Only a missing service becomes ErrServiceNotFound: a precondition's refusal or a validation failure
	// worded "… not found" must not read as the service being gone.
	req := *request
	var refused error
	if pre := request.Precondition; pre != nil {
		req.Precondition = func(svc *types.Service) error {
			refused = pre(svc)
			return refused
		}
	}
	resp, err := o.serviceController.DeleteService(ctx, &req)
	if err != nil && refused == nil && !types.IsValidationError(err) && errors.Is(err, store.ErrNotFound) {
		return resp, fmt.Errorf("%w: %s/%s", ErrServiceNotFound, request.Namespace, request.Name)
	}
	return resp, err
}

func (o *orchestrator) GetService(ctx context.Context, namespace, name string) (*types.Service, error) {
	var service types.Service
	if err := o.store.Get(ctx, types.ResourceTypeService, namespace, name, &service); err != nil {
		return nil, fmt.Errorf("failed to get service: %w", err)
	}
	return &service, nil
}

func (o *orchestrator) ListServices(ctx context.Context, namespace string) ([]*types.Service, error) {
	var services []types.Service
	if err := o.store.List(ctx, types.ResourceTypeService, namespace, &services); err != nil {
		return nil, fmt.Errorf("failed to list services: %w", err)
	}

	// Convert to pointers
	result := make([]*types.Service, len(services))
	for i := range services {
		result[i] = &services[i]
	}

	return result, nil
}

// Status and monitoring operations

func (o *orchestrator) GetServiceStatus(ctx context.Context, namespace, name string) (*types.ServiceStatusInfo, error) {
	return o.serviceController.GetServiceStatus(ctx, namespace, name)
}

func (o *orchestrator) GetInstanceStatus(ctx context.Context, namespace, instanceID string) (*types.InstanceStatusInfo, error) {
	// Get the instance from store
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	// Create status info
	statusInfo := &types.InstanceStatusInfo{
		Status:        instance.Status,
		StatusMessage: instance.StatusMessage,
		InstanceID:    instance.ID,
		NodeID:        instance.NodeID,
		CreatedAt:     instance.CreatedAt,
		UpdatedAt:     instance.UpdatedAt,
	}

	return statusInfo, nil
}

// Log operations

func (o *orchestrator) GetServiceLogs(ctx context.Context, namespace, name string, opts types.LogOptions) (io.ReadCloser, error) {
	return o.serviceController.GetServiceLogs(ctx, namespace, name, opts)
}

func (o *orchestrator) GetInstanceLogs(ctx context.Context, namespace, instanceID string, opts types.LogOptions) (io.ReadCloser, error) {
	// Get the instance from store
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	// Delegate to instance controller for log retrieval
	return o.instanceController.GetInstanceLogs(ctx, instance, opts)
}

// Execution operations

func (o *orchestrator) ExecInService(ctx context.Context, namespace, serviceName string, options types.ExecOptions) (types.ExecStream, error) {
	return o.serviceController.ExecInService(ctx, namespace, serviceName, options)
}

func (o *orchestrator) ExecInInstance(ctx context.Context, namespace, instanceID string, options types.ExecOptions) (types.ExecStream, error) {
	// Get the instance from store
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}

	// Delegate to instance controller for execution
	return o.instanceController.Exec(ctx, instance, options)
}

func (o *orchestrator) DebugInInstance(ctx context.Context, namespace, instanceID string, options types.ExecOptions) (types.ExecStream, error) {
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return nil, fmt.Errorf("failed to get instance: %w", err)
	}
	return o.instanceController.ExecDebug(ctx, instance, options)
}

// Port-forward operations (RUNE-122)

func (o *orchestrator) DialInService(ctx context.Context, namespace, serviceName string, port uint32) (net.Conn, *types.Instance, error) {
	return o.serviceController.DialInService(ctx, namespace, serviceName, port)
}

func (o *orchestrator) DialInInstance(ctx context.Context, namespace, instanceID string, port uint32) (net.Conn, *types.Instance, error) {
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get instance: %w", err)
	}
	conn, err := o.instanceController.Dial(ctx, instance, port)
	if err != nil {
		return nil, nil, err
	}
	return conn, instance, nil
}

// Lifecycle operations

func (o *orchestrator) GetInstanceByID(ctx context.Context, namespace, instanceID string) (*types.Instance, error) {
	return o.instanceController.GetInstanceByID(ctx, namespace, instanceID)
}

func (o *orchestrator) RestartService(ctx context.Context, namespace, serviceName string) (int64, int, error) {
	// A stop not yet applied would land after the restart and leave the
	// service stopped; the restart is the later request.
	if err := o.scalingController.CancelPendingStops(ctx, namespace, serviceName); err != nil {
		return 0, 0, fmt.Errorf("failed to cancel a pending stop: %w", err)
	}
	return o.serviceController.RestartService(ctx, namespace, serviceName)
}

func (o *orchestrator) RestartInstance(ctx context.Context, namespace, instanceID string) error {
	// Get the instance from store
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}

	// Delegate to instance controller for restart
	return o.instanceController.RestartInstance(ctx, instance, instancectl.RestartReasonManual)
}

func (o *orchestrator) StopService(ctx context.Context, namespace, serviceName string) error {
	return o.serviceController.StopService(ctx, namespace, serviceName)
}

func (o *orchestrator) StopInstance(ctx context.Context, namespace, instanceID string) error {
	// Get the instance from store
	instance, err := o.store.GetInstanceByID(ctx, namespace, instanceID)
	if err != nil {
		return fmt.Errorf("failed to get instance: %w", err)
	}

	// Delegate to instance controller for stop
	return o.instanceController.StopInstance(ctx, instance)
}

// Deletion operations

func (o *orchestrator) GetDeletionStatus(ctx context.Context, namespace, name string) (*types.DeletionOperation, error) {
	return o.serviceController.GetDeletionStatus(ctx, namespace, name)
}

func (o *orchestrator) ListDeletionOperations(ctx context.Context, namespace string) ([]*types.DeletionOperation, error) {
	var deletionOps []types.DeletionOperation
	err := o.store.List(ctx, types.ResourceTypeDeletionOperation, namespace, &deletionOps)
	if err != nil {
		return nil, fmt.Errorf("failed to list deletion operations: %w", err)
	}

	// Convert to pointers
	result := make([]*types.DeletionOperation, len(deletionOps))
	for i := range deletionOps {
		result[i] = &deletionOps[i]
	}

	return result, nil
}

func (o *orchestrator) WatchServices(ctx context.Context, namespace string) (<-chan store.WatchEvent, error) {
	return o.store.Watch(ctx, types.ResourceTypeService, namespace)
}

func (o *orchestrator) ListInstances(ctx context.Context, namespace string) ([]*types.Instance, error) {
	return o.instanceController.ListInstances(ctx, namespace)
}

func (o *orchestrator) ListRunningInstances(ctx context.Context, namespace string) ([]*types.Instance, error) {
	return o.instanceController.ListRunningInstances(ctx, namespace)
}

// Scaling operations

func (o *orchestrator) CreateScalingOperation(ctx context.Context, service *types.Service, params types.ScalingOperationParams) error {
	return o.scalingController.CreateScalingOperation(ctx, service, params)
}

func (o *orchestrator) GetScalingOperation(ctx context.Context, namespace, id string) (*types.ScalingOperation, error) {
	var op types.ScalingOperation
	if err := o.store.Get(ctx, types.ResourceTypeScalingOperation, namespace, id, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

func (o *orchestrator) GetActiveScalingOperation(ctx context.Context, namespace, serviceName string) (*types.ScalingOperation, error) {
	return o.scalingController.GetActiveOperation(ctx, namespace, serviceName)
}

// SetEndpointPublisher wires the networking data plane (RUNE-063)
// to the underlying instance controller.
func (o *orchestrator) SetEndpointPublisher(publisher wiring.EndpointPublisher, nodeID string) {
	o.instanceController.SetEndpointPublisher(publisher, nodeID)
}

// BindsVolumes reports whether the instance controller binds volumes.
func (o *orchestrator) BindsVolumes() bool {
	return o.instanceController.BindsVolumes()
}

// SetMountResolver wires the agent-side volumes Subsystem (RUNE-069)
// to the underlying instance controller.
// SetAdmission installs the payload-admission gate. Late-bound like the
// other Set* wiring because the orchestrator can be constructed before
// (or independently of) the API server that knows whether authentication
// is enabled. A nil gate leaves admission off.
func (o *orchestrator) SetAdmission(gate *authz.Gate) {
	o.admission = gate
}

func (o *orchestrator) SetMountResolver(resolver wiring.MountResolver) {
	o.instanceController.SetMountResolver(resolver)
}

// Compile-time proof the real controller satisfies the facade's slice.
var _ instanceOps = (*instancectl.Controller)(nil)

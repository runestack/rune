package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// DefaultNamespace is the default namespace for services.
	DefaultNamespace = "default"
)

// VIPAllocator is the minimal surface ServiceService needs to allocate
// a stable cluster VIP for each new service. Implemented by
// pkg/networking/vip.Allocator. The interface keeps service.go free of
// a dependency on the networking package and lets tests inject a fake.
type VIPAllocator interface {
	Allocate(ctx context.Context, serviceID string) (net.IP, error)
}

// ServiceService implements the gRPC ServiceService.
type ServiceService struct {
	generated.UnimplementedServiceServiceServer

	namespaceRepo *repos.NamespaceRepo
	orchestrator  orchestrator.Orchestrator
	runnerManager *manager.RunnerManager
	logger        log.Logger
	vipAllocator  VIPAllocator // optional; nil disables VIP allocation
	noIngress     bool
}

// SetNoIngress says that no node has the edge role.
func (s *ServiceService) SetNoIngress(v bool) { s.noIngress = v }

func (s *ServiceService) toProto(service *types.Service) *generated.Service {
	p := client.ServiceToProto(service)
	p.ExposeUnserved = s.noIngress && p.GetExpose().GetHost() != ""
	return p
}

// NewServiceService creates a new ServiceService with the given orchestrator and logger.
func NewServiceService(store store.Store, orchestrator orchestrator.Orchestrator, runnerManager *manager.RunnerManager, logger log.Logger) *ServiceService {
	return &ServiceService{
		namespaceRepo: repos.NewNamespaceRepo(store),
		orchestrator:  orchestrator,
		runnerManager: runnerManager,
		logger:        logger,
	}
}

// SetVIPAllocator wires in the cluster VIP allocator. Calling this is
// optional; when unset, services are created without a VIP (matching
// pre-RUNE-040 behavior). runed wires the live allocator in main.go.
func (s *ServiceService) SetVIPAllocator(a VIPAllocator) {
	s.vipAllocator = a
}

func alreadyExists(svc *types.Service) error {
	return status.Errorf(codes.AlreadyExists, "service %s/%s already exists; use UpdateService to change it",
		types.NS(svc.Namespace), svc.Name)
}

// CreateService creates a new service.
func (s *ServiceService) CreateService(ctx context.Context, req *generated.CreateServiceRequest) (*generated.ServiceResponse, error) {
	s.logger.Debug("CreateService called")

	if req.Service == nil {
		return nil, status.Error(codes.InvalidArgument, "service is required")
	}

	// Convert protobuf message to domain model
	service, err := client.ProtoToService(req.Service)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid service: %v", err)
	}
	// Create never writes over an existing service. The caller was checked
	// for services:create only, and an update needs services:update. This
	// also comes before minting an ID, so it allocates no VIP.
	if _, err := s.orchestrator.GetService(ctx, types.NS(service.Namespace), service.Name); err == nil {
		return nil, alreadyExists(service)
	}
	if err := types.CheckReservedLabels(nil, service.Labels); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// The proto has no process field today; this keeps the API refusing it,
	// as a cast does, if one is added. See types.ErrProcessNotAdmitted.
	if err := types.CheckClientProcess(service); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Identity and observed state are the server's, as on a cast. Another
	// service's ID would share its VIP allocation and collide with it in the
	// dataplane's per-ID map; a chosen VIP would intercept its traffic.
	service.ID = uuid.New().String()
	if service.Discovery != nil {
		service.Discovery.VIP = ""
	}
	service.Instances = nil
	service.Update = nil
	service.StatusReason, service.StatusMessage = "", ""

	// Set namespace to default if not provided and validate that it exists
	service.Namespace = types.NS(service.Namespace)
	// Before the VIP allocation, so a refused service holds no address.
	if err := service.Validate(); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid service: %v", err)
	}
	if err := ensureNamespaceExists(ctx, s.namespaceRepo, service.Namespace, req.EnsureNamespace); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "failed to ensure namespace exists: %v", err)
	}

	//Set Metadata with initial generation, creation and update times
	now := time.Now()
	last := service.Scale
	if last < 1 {
		last = 1
	}
	service.Metadata = &types.ServiceMetadata{
		Generation:         1,
		TemplateGeneration: 1,
		CreatedAt:          now,
		UpdatedAt:          now,
		LastNonZeroScale:   last,
	}

	// Set initial status
	service.Status = types.ServiceStatusPending

	// Allocate a stable cluster VIP (RUNE-040). The allocator is
	// idempotent per serviceID, so retries during Create are safe. We
	// allocate before validation/dependency checks because the VIP is
	// part of the service's identity once persisted.
	if s.vipAllocator != nil {
		vip, err := s.vipAllocator.Allocate(ctx, service.ID)
		if err != nil {
			s.logger.Error("Failed to allocate VIP", log.Err(err), log.Str("service_id", service.ID))
			return nil, status.Errorf(codes.ResourceExhausted, "failed to allocate cluster VIP: %v", err)
		}
		if service.Discovery == nil {
			service.Discovery = &types.ServiceDiscovery{}
		}
		service.Discovery.VIP = vip.String()
	}

	// Validate global dependency cycles including this new service
	if err := s.validateGlobalDependencyCycles(ctx, service); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "dependency validation failed: %v", err)
	}

	// If service uses container runtime, ensure Docker runner is available
	if service.Runtime == "" || service.Runtime == types.RuntimeType("container") {
		if s.runnerManager != nil {
			if _, err := s.runnerManager.GetDockerRunner(); err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "docker is not available: install Docker and ensure the daemon is running")
			}
		}
	}

	// Use orchestrator to create the service
	if err := s.orchestrator.CreateService(ctx, service); err != nil {
		if authz.IsDenied(err) {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		if store.IsAlreadyExistsError(err) {
			return nil, alreadyExists(service)
		}
		s.logger.Error("Failed to create service", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to create service: %v", err)
	}

	// Convert back to protobuf message
	return &generated.ServiceResponse{
		Service: s.toProto(service),
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: "Service created successfully",
		},
	}, nil
}

// GetService retrieves a service by name.
func (s *ServiceService) GetService(ctx context.Context, req *generated.GetServiceRequest) (*generated.ServiceResponse, error) {
	s.logger.Debug("GetService called", log.Str("name", req.Name))

	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "service name is required")
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	// Get the service from orchestrator
	s.logger.Debug("Getting service", log.Str("namespace", namespace), log.Str("name", req.Name))
	service, err := s.orchestrator.GetService(ctx, namespace, req.Name)
	if err != nil {
		if IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "service not found: %s", req.Name)
		}
		s.logger.Error("Failed to get service", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to get service: %v", err)
	}

	// Inline the service's instances so callers don't need a separate
	// ListInstances RPC just to know whether the service has healthy
	// backing instances. The CLI's `rune cast` readiness wait depends
	// on this; without it, service.Instances is always empty and the
	// wait never satisfies its scale check.
	if instances, ierr := s.getServiceInstances(ctx, namespace, service.ID); ierr != nil {
		s.logger.Warn("Failed to list instances for service",
			log.Str("namespace", namespace), log.Str("service", service.Name), log.Err(ierr))
	} else {
		service.Instances = make([]types.Instance, 0, len(instances))
		for _, inst := range instances {
			if inst != nil {
				service.Instances = append(service.Instances, *inst)
			}
		}
		enrichEmbeddedUsage(ctx, s.runnerManager, service.Instances, s.logger)
	}

	// Convert to protobuf message
	return &generated.ServiceResponse{
		Service: s.toProto(service),
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: "Service retrieved successfully",
		},
	}, nil
}

// ListServices lists services with optional filtering.
func (s *ServiceService) ListServices(ctx context.Context, req *generated.ListServicesRequest) (*generated.ListServicesResponse, error) {
	s.logger.Debug("ListServices called")

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	// Handle all namespaces case
	if namespace == "*" {
		namespace = "" // Empty string for all namespaces
	}

	// Get services from orchestrator
	services, err := s.orchestrator.ListServices(ctx, namespace)
	if err != nil {
		s.logger.Error("Failed to list services", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to list services: %v", err)
	}

	s.logger.Debug("Found services", log.Int("count", len(services)))

	kept := make([]*types.Service, 0, len(services))
	for _, service := range services {
		// Apply selector filtering (both labels and fields)
		if !matchSelectors(service, req.LabelSelector, req.FieldSelector) {
			continue
		}

		// Inline instances so the CLI's READY column can show a real
		// running/desired count instead of inferring it from
		// service.Status. Without this, `rune get services` shows
		// `Running 1/1` for any service whose status field is Running,
		// even if the underlying instance is mid-restart and not
		// actually serving. Matches what GetService already does.
		if instances, ierr := s.getServiceInstances(ctx, service.Namespace, service.ID); ierr != nil {
			s.logger.Warn("Failed to list instances for service during ListServices",
				log.Str("namespace", service.Namespace), log.Str("service", service.Name), log.Err(ierr))
		} else {
			service.Instances = make([]types.Instance, 0, len(instances))
			for _, inst := range instances {
				if inst != nil {
					service.Instances = append(service.Instances, *inst)
				}
			}
		}
		kept = append(kept, service)
	}
	enrichServicesUsage(ctx, s.runnerManager, kept, s.logger)

	protoServices := make([]*generated.Service, 0, len(kept))
	for _, service := range kept {
		protoServices = append(protoServices, s.toProto(service))
	}

	s.logger.Debug("Found proto services", log.Int("count", len(protoServices)))

	return &generated.ListServicesResponse{
		Services: protoServices,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: fmt.Sprintf("Found %d services", len(protoServices)),
		},
		Paging: &generated.PagingParams{
			Limit:  utils.ToInt32NonNegative(len(protoServices)),
			Offset: 0,
		},
	}, nil
}

// matchSelectors checks if service matches all the labels and fields in the selectors
func matchSelectors(service *types.Service, labels map[string]string, fields map[string]string) bool {
	// Check label selectors
	if len(labels) > 0 {
		// Check if the service has all the requested labels
		for key, value := range labels {
			// If service has no labels or the specific label is not found
			if service.Labels == nil {
				return false
			}

			serviceValue, exists := service.Labels[key]
			if !exists || serviceValue != value {
				return false
			}
		}
	}

	// Check field selectors
	for k, v := range fields {
		switch k {
		case "name":
			if service.Name != v {
				return false
			}
		case "namespace":
			if service.Namespace != v {
				return false
			}
		case "status":
			if string(service.Status) != v && string(service.Status.Shown()) != v {
				return false
			}
		case "runtime":
			if string(service.Runtime) != v {
				return false
			}
		default:
			// Unknown field, consider it a non-match
			return false
		}
	}

	// Match if we passed all checks
	return true
}

// UpdateService replaces an existing service's spec, scale included. What the
// client does not own is taken from the stored record inside the write, so
// nothing another writer put there is lost. A service being deleted is
// refused.
func (s *ServiceService) UpdateService(ctx context.Context, req *generated.UpdateServiceRequest) (*generated.ServiceResponse, error) {
	s.logger.Debug("UpdateService called")

	if req.Service == nil {
		return nil, status.Error(codes.InvalidArgument, "service is required")
	}

	existing, err := s.orchestrator.GetService(ctx, types.NS(req.Service.Namespace), req.Service.Name)
	if err != nil {
		if IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "service not found: %s", req.Service.Name)
		}
		s.logger.Error("Failed to get service", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to get service: %v", err)
	}

	// Convert protobuf message to domain model
	desired, err := client.ProtoToService(req.Service)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid service: %v", err)
	}
	desired.Namespace = types.NS(desired.Namespace)
	if err := types.CheckClientProcess(desired); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Validate global dependency cycles including the updated service
	if err := s.validateGlobalDependencyCycles(ctx, desired); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "dependency validation failed: %v", err)
	}

	// A record stored before IDs were required gets one minted, never the
	// client's. Its VIP is allocated here because the write below must not
	// call back into the store; the write keeps the stored one if it has one.
	identity := &types.Service{ID: existing.ID, Namespace: desired.Namespace, Name: desired.Name,
		Discovery: types.MergeServiceDiscovery(existing.Discovery, nil)}
	if identity.ID == "" {
		identity.ID = uuid.New().String()
	}
	if err := s.ensureServiceDiscoveryVIP(ctx, identity); err != nil {
		s.logger.Error("Failed to ensure service VIP", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to ensure service VIP: %v", err)
	}

	var updated *types.Service
	var refused error
	err = s.orchestrator.UpdateService(ctx, desired, func(stored, next *types.Service) error {
		if refused = carryStoredState(stored, next, existing.ID, identity); refused != nil {
			return refused
		}
		s.stampUpdate(stored, next, req.Force)
		updated = next
		return nil
	})
	switch {
	case err == nil:
	case refused != nil:
		return nil, refused
	case errors.Is(err, orchestrator.ErrServiceBeingDeleted):
		return nil, status.Errorf(codes.FailedPrecondition,
			"service %s/%s is being deleted; create it again once the delete has finished", desired.Namespace, desired.Name)
	case errors.Is(err, orchestrator.ErrServiceNotFound):
		return nil, status.Errorf(codes.NotFound, "service not found: %s", desired.Name)
	case authz.IsDenied(err):
		return nil, status.Error(codes.PermissionDenied, err.Error())
	default:
		s.logger.Error("Failed to update service", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to update service: %v", err)
	}

	// Convert back to protobuf message
	return &generated.ServiceResponse{
		Service: s.toProto(updated),
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: "Service updated successfully",
		},
	}, nil
}

// carryStoredState puts the server's own state from stored onto next, which
// holds only what the client sent. readID is the ID the update was prepared
// against, and identity holds the ID and VIP to use where stored has none.
func carryStoredState(stored, next *types.Service, readID string, identity *types.Service) error {
	if stored.ID != readID {
		// Deleted and created again since: the prepared VIP is the old one's.
		return status.Errorf(codes.Aborted, "service %s/%s was replaced while it was being updated; try again",
			stored.Namespace, stored.Name)
	}
	if err := types.CheckReservedLabels(stored.Labels, next.Labels); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if err := next.ValidateNewEnvNames(stored); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid service: %v", err)
	}
	next.ID = identity.ID

	// Every metadata field is the server's, including the ones the proto has
	// no room for, so copy it whole.
	next.Metadata = &types.ServiceMetadata{}
	if stored.Metadata != nil {
		*next.Metadata = *stored.Metadata
	}
	next.Metadata.UpdatedAt = time.Now()

	// Observed state is the server's too; a client's copy of it is ignored.
	next.Instances = stored.Instances
	next.Update = stored.Update
	next.IngressCert = stored.IngressCert
	next.Status, next.StatusReason, next.StatusMessage = stored.Status, stored.StatusReason, stored.StatusMessage

	// Cast/update payloads never carry VIP; merge operator discovery
	// fields with the persisted control-plane VIP.
	next.Discovery = types.MergeServiceDiscovery(stored.Discovery, next.Discovery)
	if identity.Discovery != nil && (next.Discovery == nil || next.Discovery.VIP == "") {
		if next.Discovery == nil {
			next.Discovery = &types.ServiceDiscovery{}
		}
		next.Discovery.VIP = identity.Discovery.VIP
	}
	return nil
}

// stampUpdate moves next's counters past stored's if the update changed
// anything, or if force asks for it.
//
// Two hashes drive two counters:
//   - the FULL hash drives Generation — "the desired state changed, go
//     reconcile", which includes scale and the update knobs;
//   - the TEMPLATE hash drives TemplateGeneration — "what a container
//     looks like changed, so existing instances must be replaced".
//
// One counter for both would roll the whole service for a scale edit. A
// forced update is an explicit "replace everything", so it is a template
// change by definition.
func (s *ServiceService) stampUpdate(stored, next *types.Service, force bool) {
	if !force && stored.CalculateHash() == next.CalculateHash() {
		s.logger.Debug("Service unchanged, keeping generation",
			log.Str("service", next.Name),
			log.Str("namespace", next.Namespace),
			log.Int64("generation", next.Metadata.Generation))
		return
	}
	from := next.Metadata.Generation
	next.Metadata.Generation++
	if force || stored.CalculateTemplateHash() != next.CalculateTemplateHash() {
		next.Metadata.TemplateGeneration = next.Metadata.Generation
	}
	next.Status = types.ServiceStatusDeploying
	s.logger.Debug("Service changed, incrementing generation",
		log.Str("service", next.Name),
		log.Str("namespace", next.Namespace),
		log.Bool("force", force),
		log.Int64("from_generation", from),
		log.Int64("to_generation", next.Metadata.Generation))
}

// validateGlobalDependencyCycles ensures that adding/updating the provided service
// does not introduce dependency cycles across all services stored in the system.
func (s *ServiceService) validateGlobalDependencyCycles(ctx context.Context, candidate *types.Service) error {
	// List all services across all namespaces
	existing, err := s.orchestrator.ListServices(ctx, "")
	if err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}

	// Build presence and adjacency including candidate's dependencies
	present := make(map[string]map[string]bool)
	adj := make(map[string][]string)

	// Index existing services and edges
	for _, svc := range existing {
		ns := svc.Namespace
		if ns == "" {
			ns = DefaultNamespace
		}
		if _, ok := present[ns]; !ok {
			present[ns] = make(map[string]bool)
		}
		present[ns][svc.Name] = true
		from := types.MakeDependencyNodeKey(ns, svc.Name)
		for _, d := range svc.Dependencies {
			depNS := d.Namespace
			if depNS == "" {
				depNS = ns
			}
			adj[from] = append(adj[from], types.MakeDependencyNodeKey(depNS, d.Service))
		}
	}

	// Add/replace candidate node and its edges
	cns := candidate.Namespace
	if cns == "" {
		cns = DefaultNamespace
	}
	if _, ok := present[cns]; !ok {
		present[cns] = make(map[string]bool)
	}
	present[cns][candidate.Name] = true
	cfrom := types.MakeDependencyNodeKey(cns, candidate.Name)
	adj[cfrom] = nil // reset edges for candidate
	for _, d := range candidate.Dependencies {
		depNS := d.Namespace
		if depNS == "" {
			depNS = cns
		}
		adj[cfrom] = append(adj[cfrom], types.MakeDependencyNodeKey(depNS, d.Service))
	}

	// Run shared cycle detection
	if errs := types.DetectDependencyCycles(adj); len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// DeleteService removes a service.
func (s *ServiceService) DeleteService(ctx context.Context, req *generated.DeleteServiceRequest) (*generated.DeleteServiceResponse, error) {
	s.logger.Debug("DeleteService called", log.Str("name", req.Name))

	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "service name is required")
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	// Check if the service exists (unless ignore_not_found is set)
	if !req.IgnoreNotFound {
		_, err := s.orchestrator.GetService(ctx, namespace, req.Name)
		if err != nil {
			if IsNotFound(err) {
				return nil, status.Errorf(codes.NotFound, "service not found: %s", req.Name)
			}
			s.logger.Error("Failed to get service", log.Err(err))
			return nil, status.Errorf(codes.Internal, "failed to get service: %v", err)
		}
	}

	// If not forced, block deletion when dependents exist. Abandoning
	// finalizers acts on a service whose deletion already passed this check.
	if !req.Force && !req.AbandonFinalizers {
		dependents, err := s.findDependents(ctx, namespace, req.Name)
		if err != nil {
			s.logger.Error("Failed to check dependents", log.Err(err))
			return nil, status.Errorf(codes.Internal, "failed to check dependents: %v", err)
		}
		if len(dependents) > 0 {
			names := make([]string, 0, len(dependents))
			for _, d := range dependents {
				names = append(names, fmt.Sprintf("%s/%s", d.Namespace, d.Name))
			}
			return nil, status.Errorf(codes.FailedPrecondition, "cannot delete %s/%s; dependents exist: %s (use --no-dependencies to override)", namespace, req.Name, strings.Join(names, ", "))
		}
	}

	// Create deletion request
	deletionRequest := &types.DeletionRequest{
		Name:           req.Name,
		Namespace:      namespace,
		Force:          req.Force,
		TimeoutSeconds: req.TimeoutSeconds,
		Detach:         req.Detach,
		DryRun:         req.DryRun,
		GracePeriod:    req.GracePeriod,
		Now:            req.Now,
		IgnoreNotFound: req.IgnoreNotFound,
		Finalizers:     req.Finalizers,

		AbandonFinalizers: req.AbandonFinalizers,
	}

	// Use the deletion controller to handle the deletion
	if s.orchestrator == nil {
		return nil, status.Error(codes.Internal, "deletion controller not available")
	}

	deletionResponse, err := s.orchestrator.DeleteService(ctx, deletionRequest)
	if types.IsValidationError(err) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if errors.Is(err, orchestrator.ErrServiceNotFound) {
		return nil, status.Errorf(codes.NotFound, "service not found: %s/%s", namespace, req.Name)
	}
	if err != nil {
		s.logger.Error("Failed to delete service", log.Err(err), log.Str("name", req.Name))
		return nil, status.Errorf(codes.Internal, "failed to delete service: %v", err)
	}

	// Convert the deletion response to the gRPC response
	response := &generated.DeleteServiceResponse{
		DeletionId: deletionResponse.DeletionID,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: deletionResponse.Status,
		},
		Warnings:   deletionResponse.Warnings,
		Errors:     deletionResponse.Errors,
		Finalizers: convertFinalizersToProto(deletionResponse.Finalizers),
	}

	return response, nil
}

// findDependents returns services that declare a dependency on target namespace/name
func (s *ServiceService) findDependents(ctx context.Context, targetNamespace, targetName string) ([]*types.Service, error) {
	// List across all namespaces
	services, err := s.orchestrator.ListServices(ctx, "")
	if err != nil {
		return nil, err
	}
	var result []*types.Service
	for _, svc := range services {
		for _, dep := range svc.Dependencies {
			ns := dep.Namespace
			if ns == "" {
				ns = svc.Namespace
			}
			if ns == targetNamespace && dep.Service == targetName {
				result = append(result, svc)
				break
			}
		}
	}
	return result, nil
}

// convertFinalizersToProto converts domain finalizers to protobuf finalizers
func convertFinalizersToProto(finalizers []types.Finalizer) []*generated.Finalizer {
	result := make([]*generated.Finalizer, len(finalizers))
	for i, finalizer := range finalizers {
		protoFinalizer := &generated.Finalizer{
			Id:        finalizer.ID,
			Type:      string(finalizer.Type),
			Status:    string(finalizer.Status),
			Error:     finalizer.Error,
			CreatedAt: finalizer.CreatedAt.Unix(),
			UpdatedAt: finalizer.UpdatedAt.Unix(),
		}

		// Set completion time if not nil
		if finalizer.CompletedAt != nil {
			protoFinalizer.CompletedAt = finalizer.CompletedAt.Unix()
		}

		// Convert dependencies
		protoDependencies := make([]*generated.FinalizerDependency, 0, len(finalizer.Dependencies))
		for _, dependency := range finalizer.Dependencies {
			protoDependencies = append(protoDependencies, &generated.FinalizerDependency{
				DependsOn: string(dependency.DependsOn),
				Required:  dependency.Required,
			})
		}
		protoFinalizer.Dependencies = protoDependencies

		result[i] = protoFinalizer
	}
	return result
}

// GetDeletionStatus gets the status of a deletion operation.
func (s *ServiceService) GetDeletionStatus(ctx context.Context, req *generated.GetDeletionStatusRequest) (*generated.GetDeletionStatusResponse, error) {
	s.logger.Debug("GetDeletionStatus called", log.Str("deletion_id", req.Name))

	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "deletion_id is required")
	}

	if s.orchestrator == nil {
		return nil, status.Error(codes.Internal, "orchestrator not available")
	}

	// Get deletion operation from orchestrator
	operation, err := s.orchestrator.GetDeletionStatus(ctx, req.Namespace, req.Name)
	if err != nil {
		s.logger.Error("Failed to get deletion status", log.Err(err), log.Str("deletion_id", req.Name))
		return nil, status.Errorf(codes.Internal, "failed to get deletion status: %v", err)
	}

	if operation == nil {
		return nil, status.Errorf(codes.NotFound, "deletion operation not found: %s", req.Name)
	}

	// Convert to protobuf message
	protoOperation, err := s.deletionOperationToProto(operation)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert deletion operation: %v", err)
	}

	return &generated.GetDeletionStatusResponse{
		Operation: protoOperation,
	}, nil
}

// ListDeletionOperations lists deletion operations with optional filtering.
func (s *ServiceService) ListDeletionOperations(ctx context.Context, req *generated.ListDeletionOperationsRequest) (*generated.ListDeletionOperationsResponse, error) {
	s.logger.Debug("ListDeletionOperations called",
		log.Str("namespace", req.Namespace),
		log.Str("status", req.Status))

	// Get deletion operations from orchestrator
	deletionOps, err := s.orchestrator.ListDeletionOperations(ctx, req.Namespace)
	if err != nil {
		s.logger.Error("Failed to list deletion operations", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to list deletion operations: %v", err)
	}

	// Filter by namespace and status
	var filteredOps []*types.DeletionOperation
	for _, op := range deletionOps {
		// Apply namespace filter if we listed from all namespaces
		if req.Namespace != "" && req.Namespace != "*" && op.Namespace != req.Namespace {
			continue
		}

		// Apply status filter if specified
		if req.Status != "" && string(op.Status) != req.Status {
			continue
		}

		// Add to filtered list (op is already a pointer)
		filteredOps = append(filteredOps, op)
	}

	// Convert to protobuf operations
	protoOperations := make([]*generated.DeletionOperation, 0, len(filteredOps))
	for _, op := range filteredOps {
		protoOp, err := s.deletionOperationToProto(op)
		if err != nil {
			s.logger.Error("Failed to convert deletion operation to proto", log.Err(err))
			continue // Skip this operation but continue with others
		}
		protoOperations = append(protoOperations, protoOp)
	}

	s.logger.Debug("Listed deletion operations",
		log.Int("total", len(deletionOps)),
		log.Int("filtered", len(filteredOps)),
		log.Int("returned", len(protoOperations)))

	return &generated.ListDeletionOperationsResponse{
		Operations: protoOperations,
	}, nil
}

// deletionOperationToProto converts a domain model deletion operation to a protobuf message.
func (s *ServiceService) deletionOperationToProto(operation *types.DeletionOperation) (*generated.DeletionOperation, error) {
	if operation == nil {
		return nil, fmt.Errorf("operation is nil")
	}

	protoOperation := &generated.DeletionOperation{
		Id:                operation.ID,
		Namespace:         operation.Namespace,
		ServiceName:       operation.ServiceName,
		TotalInstances:    utils.ToInt32NonNegative(operation.TotalInstances),
		DeletedInstances:  utils.ToInt32NonNegative(operation.DeletedInstances),
		FailedInstances:   utils.ToInt32NonNegative(operation.FailedInstances),
		StartTime:         operation.StartTime.Unix(),
		Status:            string(operation.Status),
		FailureReason:     operation.FailureReason,
		PendingOperations: operation.PendingOperations,
	}

	// Set end time if not nil
	if operation.EndTime != nil {
		protoOperation.EndTime = operation.EndTime.Unix()
	}

	// Set estimated completion time if not nil
	if operation.EstimatedCompletion != nil {
		protoOperation.EstimatedCompletion = operation.EstimatedCompletion.Unix()
	}

	// Convert finalizers
	protoFinalizers := make([]*generated.Finalizer, 0, len(operation.Finalizers))
	for _, finalizer := range operation.Finalizers {
		protoFinalizer := &generated.Finalizer{
			Id:        finalizer.ID,
			Type:      string(finalizer.Type),
			Status:    string(finalizer.Status),
			Error:     finalizer.Error,
			CreatedAt: finalizer.CreatedAt.Unix(),
			UpdatedAt: finalizer.UpdatedAt.Unix(),
		}

		// Set completion time if not nil
		if finalizer.CompletedAt != nil {
			protoFinalizer.CompletedAt = finalizer.CompletedAt.Unix()
		}

		// Convert dependencies
		protoDependencies := make([]*generated.FinalizerDependency, 0, len(finalizer.Dependencies))
		for _, dependency := range finalizer.Dependencies {
			protoDependencies = append(protoDependencies, &generated.FinalizerDependency{
				DependsOn: string(dependency.DependsOn),
				Required:  dependency.Required,
			})
		}
		protoFinalizer.Dependencies = protoDependencies

		protoFinalizers = append(protoFinalizers, protoFinalizer)
	}
	protoOperation.Finalizers = protoFinalizers

	return protoOperation, nil
}

// ScaleService changes the scale of a service.
func (s *ServiceService) ScaleService(ctx context.Context, req *generated.ScaleServiceRequest) (*generated.ServiceResponse, error) {
	s.logger.Debug("ScaleService called", log.Str("name", req.Name), log.Int("scale", int(req.Scale)))

	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "service name is required")
	}

	if req.Scale < 0 {
		return nil, status.Error(codes.InvalidArgument, "scale must be a non-negative integer")
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	// Get the service from orchestrator
	service, err := s.orchestrator.GetService(ctx, namespace, req.Name)
	if err != nil {
		if IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "service not found: %s", req.Name)
		}
		s.logger.Error("Failed to get service", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to get service: %v", err)
	}

	if service.Metadata != nil && service.Metadata.DeletionTimestamp != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"service %s/%s is being deleted; wait for that to finish", namespace, req.Name)
	}

	// Track the current scale and target scale
	currentScale := service.Scale
	targetScale := int(req.Scale)

	// Cast's claim rule, applied when scaling up: one `claim:` volume cannot
	// be shared by several replicas, and a replica past the first would only
	// stall waiting for it. Scaling down is always allowed, so a service
	// stored before the rule can still shrink.
	if targetScale > currentScale {
		owner := fmt.Sprintf("service %q", service.Name)
		if err := types.ValidateClaimScale(owner, targetScale, service.Volumes); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	// Update last non-zero scale if scaling to >0
	if targetScale > 0 {
		if service.Metadata == nil {
			service.Metadata = &types.ServiceMetadata{}
		}
		if targetScale > service.Metadata.LastNonZeroScale {
			service.Metadata.LastNonZeroScale = targetScale
		}
	}

	// An operation is created even at the target scale: it supersedes any
	// earlier request still in progress, which would otherwise move the
	// service away again.
	params := types.ScalingOperationParams{
		ID:              fmt.Sprintf("scale-%s-%d", service.Name, time.Now().UnixNano()),
		CurrentScale:    currentScale,
		TargetScale:     targetScale,
		StepSize:        1,  // Default step size
		IntervalSeconds: 30, // Default interval
		IsGradual:       req.Mode == generated.ScalingMode_SCALING_MODE_GRADUAL,
	}

	// Override defaults if gradual scaling is requested
	if params.IsGradual {
		if req.StepSize > 0 {
			params.StepSize = int(req.StepSize)
		}
		if req.IntervalSeconds > 0 {
			params.IntervalSeconds = int(req.IntervalSeconds)
		}
	}

	// Initiate scaling operation; ScalingController will drive service.Scale updates
	err = s.orchestrator.CreateScalingOperation(ctx, service, params)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to initiate scaling: %v", err)
	}

	message := fmt.Sprintf("Scaling operation initiated to %d", targetScale)
	if currentScale == targetScale {
		message = fmt.Sprintf("Service already at scale %d", targetScale)
	}
	return &generated.ServiceResponse{
		Service:            s.toProto(service),
		ScalingOperationId: params.ID,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: message,
		},
	}, nil
}

// RestartService restarts a service in place (issue #140): one atomic
// template restamp on the server makes the reconciler replace every instance
// at the current spec, without the desired scale ever dipping through zero.
// The response carries the stamped template generation — instances created
// for this restart record a generation >= it, which is what clients wait on.
func (s *ServiceService) RestartService(ctx context.Context, req *generated.RestartServiceRequest) (*generated.RestartServiceResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "service name is required")
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	templateGeneration, scale, err := s.orchestrator.RestartService(ctx, namespace, req.Name)
	if err != nil {
		if IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "service not found: %s", req.Name)
		}
		s.logger.Error("Failed to restart service",
			log.Str("service", req.Name),
			log.Str("namespace", namespace),
			log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to restart service: %v", err)
	}

	s.logger.Info("Service restart initiated",
		log.Str("service", req.Name),
		log.Str("namespace", namespace),
		log.Int64("template_generation", templateGeneration),
		log.Int("scale", scale))

	return &generated.RestartServiceResponse{
		TemplateGeneration: templateGeneration,
		Scale:              int32(scale), //nolint:gosec // scale is bounded far below int32
	}, nil
}

// IsNotFound reports a missing record. A store failure that merely says
// "not found", as Badger's does for a missing value-log file, is not one, and
// must not be answered as NotFound.
func IsNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

// WatchServices watches services for changes.
func (s *ServiceService) WatchServices(req *generated.WatchServicesRequest, stream generated.ServiceService_WatchServicesServer) error {
	s.logger.Debug("WatchServices called",
		log.Str("namespace", req.Namespace),
		log.Int("labelSelector", len(req.LabelSelector)),
		log.Int("fieldSelector", len(req.FieldSelector)))

	ctx := stream.Context()

	// Set default namespace if not specified
	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	// Start watching for service changes from orchestrator
	watchCh, err := s.orchestrator.WatchServices(ctx, namespace)
	if err != nil {
		s.logger.Error("Failed to watch services", log.Err(err))
		return status.Errorf(codes.Internal, "failed to watch services: %v", err)
	}

	// Initialize with current services (simulating ADDED events for all existing services)
	services, err := s.orchestrator.ListServices(ctx, namespace)
	if err != nil {
		s.logger.Error("Failed to list services", log.Err(err))
		return status.Errorf(codes.Internal, "failed to list initial services: %v", err)
	}

	// Send all existing services as ADDED events
	for _, service := range services {

		// Apply selector filtering
		if !matchSelectors(service, req.LabelSelector, req.FieldSelector) {
			continue
		}

		// Send to client
		err = stream.Send(&generated.WatchServicesResponse{
			Service:   s.toProto(service),
			EventType: generated.EventType_EVENT_TYPE_ADDED,
			Status:    &generated.Status{Code: int32(codes.OK)},
		})
		if err != nil {
			s.logger.Error("Failed to send initial service", log.Err(err))
			return status.Errorf(codes.Internal, "failed to send initial service: %v", err)
		}
	}

	// Watch loop - continue until client disconnects or context is cancelled
	for {
		select {
		case <-ctx.Done():
			s.logger.Debug("Watch context cancelled")
			return nil

		case event, ok := <-watchCh:
			if !ok {
				s.logger.Debug("Watch channel closed")
				return nil
			}

			// Only handle events for services
			if event.ResourceType != types.ResourceTypeService {
				continue
			}

			// Convert to typed service
			var service types.Service
			if typedService, ok := event.Resource.(*types.Service); ok {
				service = *typedService
			} else {
				// Use JSON marshaling/unmarshaling for conversion
				rawData, err := json.Marshal(event.Resource)
				if err != nil {
					s.logger.Warn("Failed to marshal service data", log.Err(err))
					continue
				}

				if err := json.Unmarshal(rawData, &service); err != nil {
					s.logger.Warn("Failed to unmarshal service data", log.Err(err))
					continue
				}
			}

			// Apply selector filtering
			if !matchSelectors(&service, req.LabelSelector, req.FieldSelector) {
				continue
			}

			// Map store event type to proto event type
			var eventType generated.EventType
			switch event.Type {
			case store.WatchEventCreated:
				eventType = generated.EventType_EVENT_TYPE_ADDED
			case store.WatchEventUpdated:
				eventType = generated.EventType_EVENT_TYPE_MODIFIED
			case store.WatchEventDeleted:
				eventType = generated.EventType_EVENT_TYPE_DELETED
			default:
				eventType = generated.EventType_EVENT_TYPE_UNSPECIFIED
			}

			// Send to client
			err = stream.Send(&generated.WatchServicesResponse{
				Service:   s.toProto(&service),
				EventType: eventType,
				Status:    &generated.Status{Code: int32(codes.OK)},
			})
			if err != nil {
				s.logger.Error("Failed to send watch event", log.Err(err))
				return status.Errorf(codes.Internal, "failed to send watch event: %v", err)
			}
		}
	}
}

// getServiceInstances retrieves and filters instances for a specific service
func (s *ServiceService) getServiceInstances(ctx context.Context, namespace, serviceID string) ([]*types.Instance, error) {
	// Get instances from orchestrator
	allInstances, err := s.orchestrator.ListInstances(ctx, namespace)
	if err != nil {
		return nil, err
	}

	// Filter instances that belong to this service and are not deleted
	var instances []*types.Instance
	for _, inst := range allInstances {
		if inst.ServiceID == serviceID && inst.Status != types.InstanceStatusDeleted {
			instances = append(instances, inst)
		}
	}
	return instances, nil
}

// WatchScaling watches a service for scaling status changes and streams updates to the client.
func (s *ServiceService) WatchScaling(req *generated.WatchScalingRequest, stream generated.ServiceService_WatchScalingServer) error {
	s.logger.Debug("WatchScaling called",
		log.Str("service", req.ServiceName),
		log.Str("namespace", req.Namespace),
		log.Int("targetScale", int(req.TargetScale)))

	if req.ServiceName == "" {
		return status.Error(codes.InvalidArgument, "service name is required")
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	ctx := stream.Context()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	// Track consecutive completions for stability
	consecutiveCompletions := 0
	const requiredCompletions = 2

	for {
		select {
		case <-ctx.Done():
			return nil

		case <-ticker.C:
			// The operation is read before the service, so that a completed
			// one's scale is already written.
			var op *types.ScalingOperation
			if req.OperationId != "" {
				op = s.followScaleRequest(ctx, namespace, req.OperationId)
			}

			// Get current service state
			service, err := s.orchestrator.GetService(ctx, namespace, req.ServiceName)
			if err != nil {
				if IsNotFound(err) {
					return status.Errorf(codes.NotFound, "service not found: %s/%s", namespace, req.ServiceName)
				}
				s.logger.Error("Failed to get service for scaling watch", log.Err(err))
				return status.Errorf(codes.Internal, "failed to get service: %v", err)
			}

			if why := scaleRequestEnded(op, service); why != "" {
				return stream.Send(&generated.ScalingStatusResponse{
					CurrentScale: utils.ToInt32NonNegative(service.Scale),
					TargetScale:  req.TargetScale,
					Status:       &generated.Status{Code: int32(codes.Aborted), Message: why},
				})
			}

			// Get and count instances
			instances, err := s.getServiceInstances(ctx, namespace, service.ID)
			if err != nil {
				s.logger.Error("Failed to get service instances", log.Err(err))
				return status.Errorf(codes.Internal, "failed to get service instances: %v", err)
			}

			summary := summarizeInstances(instances)

			// Determine if scaling is complete
			isComplete, targetScale := s.isScalingComplete(service, instances, summary, req.TargetScale)

			// Create and send response
			response := &generated.ScalingStatusResponse{
				CurrentScale:         utils.ToInt32NonNegative(service.Scale),
				TargetScale:          targetScale,
				RunningInstances:     utils.ToInt32NonNegative(summary.running),
				PendingInstances:     utils.ToInt32NonNegative(summary.pending),
				FailedInstances:      utils.ToInt32NonNegative(summary.failed),
				StalledInstances:     utils.ToInt32NonNegative(summary.stalled),
				TerminatingInstances: utils.ToInt32NonNegative(summary.terminating),
				Problems:             summary.problems,
				Complete:             isComplete,
				Status: &generated.Status{
					Code:    int32(codes.OK),
					Message: fmt.Sprintf("Service '%s' scaling progress", req.ServiceName),
				},
			}

			if err := stream.Send(response); err != nil {
				s.logger.Error("Failed to send scaling status", log.Err(err))
				return err
			}

			// Handle completion logic
			if isComplete {
				consecutiveCompletions++
				if consecutiveCompletions >= requiredCompletions {
					s.logger.Info("Scaling completed",
						log.Str("service", req.ServiceName),
						log.Str("namespace", namespace),
						log.Int("scale", int(targetScale)))
					return nil
				}
			} else {
				consecutiveCompletions = 0
			}
		}
	}
}

// followScaleRequest reads a scale request's operation, or the one that
// superseded it with the same target, since that one carries the request on.
// Nil if it cannot be read.
func (s *ServiceService) followScaleRequest(ctx context.Context, namespace, id string) *types.ScalingOperation {
	op, err := s.orchestrator.GetScalingOperation(ctx, namespace, id)
	for hops := 0; err == nil && hops < 10 && op.Status == types.ScalingOperationStatusCancelled && op.SupersededBy != ""; hops++ {
		next, nerr := s.orchestrator.GetScalingOperation(ctx, namespace, op.SupersededBy)
		if nerr != nil || next.TargetScale != op.TargetScale {
			break
		}
		op = next
	}
	if err != nil {
		s.logger.Debug("Scaling operation not readable", log.Str("operation_id", id), log.Err(err))
		return nil
	}
	return op
}

// scaleRequestEnded says why the request behind op will not complete, if it
// won't: a later request superseded it, it failed, or the service was scaled
// again after it completed.
func scaleRequestEnded(op *types.ScalingOperation, service *types.Service) string {
	if op == nil {
		return ""
	}
	switch {
	case op.Status == types.ScalingOperationStatusCancelled:
		return fmt.Sprintf("scaling %s to %d stopped: %s", service.Name, op.TargetScale, op.FailureReason)
	case op.Status == types.ScalingOperationStatusFailed:
		return fmt.Sprintf("scaling %s to %d failed: %s", service.Name, op.TargetScale, op.FailureReason)
	case op.Status == types.ScalingOperationStatusCompleted && service.Scale != op.TargetScale:
		return fmt.Sprintf("scaling %s to %d stopped: the scale was changed to %d by another request",
			service.Name, op.TargetScale, service.Scale)
	}
	return ""
}

// isScalingComplete determines if scaling is complete based on service state and target.
//
// Scale-to-0 used to require len(instances)==0, which made drain wait on
// retention-GC to delete Stopped/Failed records — a 10m hang in practice.
// We now treat drain as complete when no instance is "live" (Pending,
// Created, Starting, Running). Terminal records (Stopped, Failed, Exited)
// can linger; the operator's intent (no live capacity) has been met.
func (s *ServiceService) isScalingComplete(service *types.Service, instances []*types.Instance, summary instanceSummary, targetScale int32) (bool, int32) {
	if targetScale == 0 {
		isComplete := summary.live == 0
		s.logger.Debug("Scale to zero check",
			log.Int("live", summary.live),
			log.Int("terminating", summary.terminating),
			log.Int("total", len(instances)),
			log.Bool("complete", isComplete))
		return isComplete, 0
	}

	// Scale up/down: complete when service scale and running instances match target.
	// An instance that can't be inspected keeps its last status, so the count
	// proves nothing then. Nor while a slot waits before its replacement: a
	// scale down passes through the right count while it removes the others.
	isComplete := service.Scale == int(targetScale) && summary.running == int(targetScale) &&
		service.StatusReason != types.ServiceReasonUnknown && service.StatusReason != types.ServiceReasonRestartBackoff
	s.logger.Debug("Scale up/down check",
		log.Int("service_scale", service.Scale),
		log.Int("target_scale", int(targetScale)),
		log.Int("running_instances", summary.running),
		log.Int("failed", summary.failed),
		log.Int("stalled", summary.stalled),
		log.Bool("complete", isComplete))
	return isComplete, targetScale
}

// instanceSummary captures the counts and bounded problem list that
// WatchScaling streams to the client. Kept package-local so additions
// don't ripple through the codebase.
type instanceSummary struct {
	running     int
	pending     int
	failed      int
	stalled     int
	terminating int
	// live = running + pending + terminating-ish-startup states. The
	// drain (target=0) is "complete" precisely when live==0; Stopped
	// or Failed instances awaiting GC do not block completion.
	live     int
	problems []*generated.InstanceProblem
}

// maxProblemsInStream bounds the per-tick problems slice so a service
// with 50 failing instances doesn't bloat the watch stream. The CLI
// prints these verbatim — 3 is enough to be actionable.
const maxProblemsInStream = 3

// summarizeInstances classifies instances into the counts and bounded
// problem list emitted on each WatchScaling tick. Priority for the
// problems slot: Stalled (terminal, reconciler gave up) > Failed >
// Terminating-stuck > Starting-with-restarts. We stop appending once
// maxProblemsInStream is reached.
func summarizeInstances(instances []*types.Instance) instanceSummary {
	var out instanceSummary
	// Pass 1: counts. We split the priority pass into a second loop so
	// the problems slice is ordered by severity, not iteration order.
	for _, inst := range instances {
		switch inst.Status {
		case types.InstanceStatusRunning:
			out.running++
			out.live++
		case types.InstanceStatusPending,
			types.InstanceStatusCreated,
			types.InstanceStatusInitializing,
			types.InstanceStatusStarting:
			out.pending++
			out.live++
		case types.InstanceStatusFailed:
			out.failed++
		case types.InstanceStatusStalled:
			out.stalled++
		case types.InstanceStatusTerminating:
			// Terminating instances are still consuming resources; drain
			// is not actually done until they hit a terminal status. The
			// client surfaces the stuck-Terminating case with a dedicated
			// detach reason rather than completing prematurely.
			out.terminating++
			out.live++
		}
	}

	appendProblem := func(inst *types.Instance) {
		if len(out.problems) >= maxProblemsInStream {
			return
		}
		reason := inst.FailureReason
		if reason == "" {
			reason = inst.StatusReason
		}
		var restartCount int
		if inst.Metadata != nil {
			restartCount = inst.Metadata.RestartCount
		}
		out.problems = append(out.problems, &generated.InstanceProblem{
			Name:         inst.Name,
			Status:       string(inst.Status),
			Reason:       reason,
			Message:      inst.StatusMessage,
			RestartCount: utils.ToInt32NonNegative(restartCount),
		})
	}

	// Severity pass: Stalled first, then Failed, then Terminating,
	// then Starting/Pending with non-zero restart count.
	for _, inst := range instances {
		if inst.Status == types.InstanceStatusStalled {
			appendProblem(inst)
		}
	}
	for _, inst := range instances {
		if inst.Status == types.InstanceStatusFailed {
			appendProblem(inst)
		}
	}
	for _, inst := range instances {
		if inst.Status == types.InstanceStatusTerminating {
			appendProblem(inst)
		}
	}
	for _, inst := range instances {
		switch inst.Status {
		case types.InstanceStatusStarting,
			types.InstanceStatusPending,
			types.InstanceStatusCreated:
			if inst.Metadata != nil && inst.Metadata.RestartCount > 0 {
				appendProblem(inst)
			}
		}
	}

	return out
}

// ensureServiceDiscoveryVIP assigns Service.Discovery.VIP from the cluster
// allocator on every create/update. Idempotent per service ID.
func (s *ServiceService) ensureServiceDiscoveryVIP(ctx context.Context, svc *types.Service) error {
	if s.vipAllocator == nil || svc == nil || svc.ID == "" {
		return nil
	}
	if svc.Discovery != nil && svc.Discovery.VIP != "" {
		return nil
	}
	vip, err := s.vipAllocator.Allocate(ctx, svc.ID)
	if err != nil {
		return fmt.Errorf("allocate VIP for %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	if svc.Discovery == nil {
		svc.Discovery = &types.ServiceDiscovery{}
	}
	svc.Discovery.VIP = vip.String()
	return nil
}

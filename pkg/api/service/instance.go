package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// InstanceService implements the gRPC InstanceService.
type InstanceService struct {
	generated.UnimplementedInstanceServiceServer

	store         store.Store
	runnerManager manager.IRunnerManager
	logger        log.Logger
	bindsVolumes  func() bool
}

// SetBindsVolumes tells the service whether the orchestrator binds the
// volumes instances mount. It is read at each start, because the binder
// gets its node identity only after runed starts.
func (s *InstanceService) SetBindsVolumes(binds func() bool) {
	s.bindsVolumes = binds
}

// NewInstanceService creates a new InstanceService with the given store, runners, and logger.
func NewInstanceService(store store.Store, runnerManager manager.IRunnerManager, logger log.Logger) *InstanceService {
	return &InstanceService{
		store:         store,
		runnerManager: runnerManager,
		logger:        logger.WithComponent("instance-service"),
	}
}

// GetInstance retrieves an instance by ID.
func (s *InstanceService) GetInstance(ctx context.Context, req *generated.GetInstanceRequest) (*generated.InstanceResponse, error) {
	s.logger.Debug("GetInstance called", log.Str("id", req.Id))

	if req.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "instance ID is required")
	}

	instance, err := s.loadInstance(ctx, req.Namespace, req.Id)
	if err != nil {
		return nil, err
	}

	// Get instance status from the appropriate runner
	var status types.InstanceStatus
	var statusErr error

	runnerToUse, err := s.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return nil, err
	}

	status, statusErr = runnerToUse.Status(ctx, instance)

	if statusErr != nil {
		s.logger.Warn("Failed to get instance status", log.Str("id", req.Id), log.Err(statusErr))
		// We'll continue with the stored status, just log the error
	} else {
		instance.Status = mergeInstanceStatus(instance.Status, status)
	}

	// Attach live resource usage (best-effort).
	enrichInstancesUsage(ctx, s.runnerManager, []*types.Instance{instance}, s.logger)

	// Convert to protobuf message
	protoInstance, err := s.instanceModelToProto(instance)
	if err != nil {
		return nil, fmt.Errorf("failed to convert instance to proto: %v", err)
	}

	return &generated.InstanceResponse{
		Instance: protoInstance,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: "Instance retrieved successfully",
		},
	}, nil
}

// loadInstance fetches the full domain-model instance from the store. Use it
// rather than the proto whenever a caller needs a real instance object: the
// wire form is the redacted external view and drops the instance's
// environment and resolved secret mounts.
//
// A missing instance is NotFound, not Internal. Blanket-wrapping it as
// Internal made "this id doesn't exist" indistinguishable from a real store
// failure, so callers that probe-then-fall-back (the CLI target resolver
// tries GetInstance by id before matching by name) logged a scary ERROR on
// every successful name lookup. Matches the mapping the namespace/volume/
// describe services already use.
func (s *InstanceService) loadInstance(ctx context.Context, namespace, id string) (*types.Instance, error) {
	if namespace == "" {
		namespace = DefaultNamespace
	}
	instance, err := s.store.GetInstanceByID(ctx, namespace, id)
	if err != nil {
		if store.IsNotFoundError(err) {
			return nil, status.Errorf(codes.NotFound, "instance %s/%s not found", namespace, id)
		}
		return nil, status.Errorf(codes.Internal, "failed to get instance: %v", err)
	}
	return instance, nil
}

// ListInstances lists instances with optional filtering.
func (s *InstanceService) ListInstances(ctx context.Context, req *generated.ListInstancesRequest) (*generated.ListInstancesResponse, error) {
	s.logger.Debug("ListInstances called")

	namespace := req.Namespace
	if namespace == "" {
		namespace = DefaultNamespace
	}

	// Get instances from the store
	var storeInstances []types.Instance
	err := s.store.List(ctx, types.ResourceTypeInstance, namespace, &storeInstances)
	if err != nil {
		s.logger.Error("Failed to list instances", log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to list instances: %v", err)
	}

	// Convert to domain model instances
	instances := make([]*types.Instance, 0, len(storeInstances))
	for _, instance := range storeInstances {

		// Apply service name filter if provided.
		// NOTE: req.ServiceName carries the service *name*,
		// not the service UUID. Compare against instance.ServiceName, not
		// instance.ServiceID, otherwise every name-filtered list returns
		// empty and downstream renderers (e.g. `rune get service <name>`)
		// show "0/N ready" and "no instances yet" for healthy services.
		if req.ServiceName != "" && instance.ServiceName != req.ServiceName {
			continue
		}

		// Apply node ID filter if provided
		if req.NodeId != "" && instance.NodeID != req.NodeId {
			continue
		}

		// Apply status filter if provided
		if req.Status != generated.InstanceStatus_INSTANCE_STATUS_UNSPECIFIED {
			protoStatus := s.instanceStatusToProto(instance.Status)
			if protoStatus != req.Status {
				continue
			}
		}

		instances = append(instances, &instance)
	}

	// Merge live runner status onto each stored record first, so the
	// usage enrichment below only samples instances that are actually
	// Running.
	for _, instance := range instances {
		runnerToUse, err := s.runnerManager.GetInstanceRunner(instance)
		if err != nil {
			return nil, err
		}
		if status, statusErr := runnerToUse.Status(ctx, instance); statusErr == nil {
			instance.Status = mergeInstanceStatus(instance.Status, status)
		}
	}

	// Attach live resource usage (best-effort, concurrent, bounded).
	enrichInstancesUsage(ctx, s.runnerManager, instances, s.logger)

	// Convert to protobuf messages
	protoInstances := make([]*generated.Instance, 0, len(instances))
	for _, instance := range instances {
		protoInstance, err := s.instanceModelToProto(instance)
		if err != nil {
			s.logger.Error("Failed to convert instance to proto", log.Err(err))
			continue
		}

		protoInstances = append(protoInstances, protoInstance)
	}

	return &generated.ListInstancesResponse{
		Instances: protoInstances,
		Status: &generated.Status{
			Code:    int32(codes.OK),
			Message: fmt.Sprintf("Found %d instances", len(protoInstances)),
		},
		Paging: &generated.PagingParams{
			Limit:  utils.ToInt32NonNegative(len(protoInstances)),
			Offset: 0,
		},
	}, nil
}

// StartInstance starts an instance.
func (s *InstanceService) StartInstance(ctx context.Context, req *generated.InstanceActionRequest) (*generated.InstanceResponse, error) {
	s.logger.Debug("StartInstance called", log.Str("id", req.Id))

	if req.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "instance ID is required")
	}

	// Load the instance from the store rather than round-tripping it through
	// the proto: the wire form is deliberately redacted (no environment, no
	// resolved secret mounts), so a proto-derived model is not a faithful
	// object to hand a runner.
	instance, err := s.loadInstance(ctx, "", req.Id)
	if err != nil {
		return nil, err
	}
	if err := s.checkVolumes(ctx, instance); err != nil {
		return nil, err
	}
	return s.start(ctx, instance)
}

func (s *InstanceService) start(ctx context.Context, instance *types.Instance) (*generated.InstanceResponse, error) {
	runnerToUse, err := s.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return nil, err
	}
	if err := runnerToUse.Start(ctx, instance); err != nil {
		s.logger.Error("Failed to start instance", log.Str("id", instance.ID), log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to start instance: %v", err)
	}
	return s.GetInstance(ctx, &generated.GetInstanceRequest{Id: instance.ID})
}

// checkVolumes refuses to start an instance's container where the
// orchestrator's binder would not let it use its volumes. Starting goes
// straight to the runner, and the stored status stays as it was, so a
// container started here is invisible to later binds: it must not be one
// that another instance could be given the volume alongside.
//
//   - An instance the orchestrator retired (Failed, Deleted) may have a
//     replacement that holds or will take its volumes.
//   - A volume bound to another node is not mounted on this one.
//   - The binder's rule (types.VolumeHolder) decides whether a user stops it.
//   - A writer of a ReadWriteOnce volume claimed by another instance would
//     be a second writer once that instance starts.
//   - With a binder, an unbound volume is not mounted on any node, so the
//     container would write to the node's own disk instead. Without one
//     volumes are never bound, and containers use them as they are.
func (s *InstanceService) checkVolumes(ctx context.Context, instance *types.Instance) error {
	if instance.Metadata == nil || len(instance.Metadata.VolumeMounts) == 0 {
		return nil
	}
	if instance.Status == types.InstanceStatusFailed || instance.Status == types.InstanceStatusDeleted {
		return status.Errorf(codes.FailedPrecondition,
			"instance %s/%s is %s, so another instance may hold its volumes; %s instead",
			instance.Namespace, instance.Name, instance.Status, restartHint(instance))
	}
	var instances []types.Instance
	if err := s.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
		return status.Errorf(codes.Internal, "check which instances use its volumes: %v", err)
	}
	for _, m := range instance.Metadata.VolumeMounts {
		vol, err := s.mountedVolume(ctx, instance, m)
		if err != nil {
			return err
		}
		binds := s.bindsVolumes != nil && s.bindsVolumes()
		if err := checkVolumeForStart(vol, instance, m.ReadOnly, instances, binds); err != nil {
			return err
		}
	}
	return nil
}

func (s *InstanceService) mountedVolume(ctx context.Context, instance *types.Instance, m types.ResolvedVolumeMount) (types.Volume, error) {
	ns := m.VolumeNamespace
	if ns == "" {
		ns = instance.Namespace
	}
	var vol types.Volume
	if err := s.store.Get(ctx, types.ResourceTypeVolume, types.NS(ns), m.VolumeName, &vol); err != nil {
		if store.IsNotFoundError(err) {
			return vol, status.Errorf(codes.FailedPrecondition, "volume %s/%s no longer exists; %s instead", ns, m.VolumeName, restartHint(instance))
		}
		return vol, status.Errorf(codes.Internal, "get volume %s/%s: %v", ns, m.VolumeName, err)
	}
	return vol, nil
}

// restartHint names the command that replaces instance through the
// orchestrator, which checks and binds its volumes.
func restartHint(instance *types.Instance) string {
	if instance.ServiceName == "" {
		return "`rune restart` its service"
	}
	return fmt.Sprintf("`rune restart %s -n %s`", instance.ServiceName, types.NS(instance.Namespace))
}

func checkVolumeForStart(vol types.Volume, instance *types.Instance, readOnly bool, instances []types.Instance, binds bool) error {
	if vol.BoundNode == "" {
		if !binds {
			return nil
		}
		return status.Errorf(codes.FailedPrecondition, "volume %s/%s isn't bound; %s so it binds",
			vol.Namespace, vol.Name, restartHint(instance))
	}
	node := instance.NodeID
	if node == "" {
		node = vol.BoundNode // as types.VolumeUsers assumes
	}
	users := types.VolumeUsers(vol, instances, instance.ID)
	if holder := types.VolumeHolder(vol, users, node, readOnly); holder != nil {
		return status.Error(codes.FailedPrecondition, types.VolumeInUseError(vol, *holder, node).Error())
	}
	if vol.BoundNode != node {
		return status.Errorf(codes.FailedPrecondition,
			"volume %s/%s is bound to node %s, not node %s where this instance runs; %s instead",
			vol.Namespace, vol.Name, vol.BoundNode, node, restartHint(instance))
	}
	rwo := vol.AccessMode != types.AccessModeRWX && vol.AccessMode != types.AccessModeROX
	if !readOnly && rwo {
		if claimNS, claimName, ok := strings.Cut(vol.BoundClaim, "/"); ok && !strings.Contains(claimName, "/") &&
			(claimName != instance.Name || types.NS(claimNS) != types.NS(instance.Namespace)) {
			return status.Errorf(codes.FailedPrecondition,
				"volume %s/%s is claimed by instance %s, and the volume is %s; %s instead",
				vol.Namespace, vol.Name, vol.BoundClaim, vol.AccessMode, restartHint(instance))
		}
	}
	return nil
}

// StopInstance stops an instance.
func (s *InstanceService) StopInstance(ctx context.Context, req *generated.InstanceActionRequest) (*generated.InstanceResponse, error) {
	s.logger.Debug("StopInstance called", log.Str("id", req.Id))

	if req.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "instance ID is required")
	}

	// See StartInstance: the redacted wire form is not a faithful model.
	instance, err := s.loadInstance(ctx, "", req.Id)
	if err != nil {
		return nil, err
	}

	runnerToUse, err := s.runnerManager.GetInstanceRunner(instance)
	if err != nil {
		return nil, err
	}

	// Set timeout
	timeout := time.Duration(30) * time.Second
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}

	// Stop the instance
	if err := runnerToUse.Stop(ctx, instance, timeout); err != nil {
		s.logger.Error("Failed to stop instance", log.Str("id", req.Id), log.Err(err))
		return nil, status.Errorf(codes.Internal, "failed to stop instance: %v", err)
	}

	// Get the updated instance
	return s.GetInstance(ctx, &generated.GetInstanceRequest{Id: req.Id})
}

// RestartInstance restarts an instance.
func (s *InstanceService) RestartInstance(ctx context.Context, req *generated.InstanceActionRequest) (*generated.InstanceResponse, error) {
	s.logger.Debug("RestartInstance called", log.Str("id", req.Id))

	if req.Id == "" {
		return nil, status.Error(codes.InvalidArgument, "instance ID is required")
	}

	// Checked once, before stopping, so a restart that may not start again
	// leaves the instance as it was.
	instance, err := s.loadInstance(ctx, "", req.Id)
	if err != nil {
		return nil, err
	}
	if err := s.checkVolumes(ctx, instance); err != nil {
		return nil, err
	}
	if _, err := s.StopInstance(ctx, req); err != nil {
		return nil, err
	}
	return s.start(ctx, instance)
}

// instanceModelToProto converts a domain model instance to a protobuf message.
//
// This is a *redacting* conversion, and the redaction is the point. An
// instance record carries fully-resolved secret material — Environment folds
// in envFrom secret data and {{secret:...}} interpolation, and
// Metadata.SecretMounts carries mounted secret payloads. The read path this
// feeds (GetInstance/ListInstances) is authorized by instances:get/list,
// which readonly holds and which is strictly weaker than the secrets:reveal
// verb that gates the same plaintext on SecretService. So neither field
// crosses the wire. See instance.proto (`reserved 16`) and
// TestInstanceModelToProto_DropsSecretMaterial.
func (s *InstanceService) instanceModelToProto(instance *types.Instance) (*generated.Instance, error) {
	if instance == nil {
		return nil, fmt.Errorf("instance is nil")
	}

	protoInstance := &generated.Instance{
		Id:            instance.ID,
		Runner:        string(instance.Runner),
		Namespace:     instance.Namespace,
		Name:          instance.Name,
		ServiceId:     instance.ServiceID,
		ServiceName:   instance.ServiceName,
		NodeId:        instance.NodeID,
		Ip:            instance.IP,
		StatusMessage: instance.StatusMessage,
		ContainerId:   instance.ContainerID,
		Pid:           utils.ToInt32NonNegative(instance.PID),
		Labels:        instance.Labels,
		Metadata: &generated.InstanceMetadata{
			Generation:   utils.ToInt32NonNegative64(instance.Metadata.ServiceGeneration),
			RestartCount: utils.ToInt32NonNegative(instance.Metadata.RestartCount),
		},
		CreatedAt: instance.CreatedAt.Format(time.RFC3339),
		UpdatedAt: instance.UpdatedAt.Format(time.RFC3339),
	}

	if instance.Metadata.DeletionTimestamp != nil {
		protoInstance.Metadata.DeletionTimestamp = instance.Metadata.DeletionTimestamp.Format(time.RFC3339)
	}

	// Failed-instance retention bookkeeping. FailedAt distinguishes a true
	// tombstone (a preserved container from the retention path) from a
	// transient Failed state (e.g. create/start error). The CLI uses this
	// pair to decide what to hide behind `--show-failed`.
	if instance.FailedAt != nil {
		protoInstance.FailedAt = instance.FailedAt.Format(time.RFC3339)
	}
	protoInstance.FailureReason = instance.FailureReason
	protoInstance.Ready = instance.Ready
	if instance.ReadyChangedAt != nil {
		protoInstance.ReadyChangedAt = instance.ReadyChangedAt.Format(time.RFC3339)
	}

	// Convert status
	protoInstance.Status = s.instanceStatusToProto(instance.Status)

	// Convert resources
	if instance.Resources != nil {
		protoInstance.Resources = &generated.Resources{
			Cpu: &generated.ResourceLimit{
				Request: instance.Resources.CPU.Request,
				Limit:   instance.Resources.CPU.Limit,
			},
			Memory: &generated.ResourceLimit{
				Request: instance.Resources.Memory.Request,
				Limit:   instance.Resources.Memory.Limit,
			},
		}
	}

	// Live usage sample (nil when the runner can't report it — clients
	// must treat absent as unknown, not 0).
	protoInstance.Usage = client.InstanceUsageToProto(instance.Usage)

	return protoInstance, nil
}

// instanceStatusToProto converts a domain model instance status to a protobuf enum value.
func (s *InstanceService) instanceStatusToProto(status types.InstanceStatus) generated.InstanceStatus {
	switch status {
	case types.InstanceStatusPending:
		return generated.InstanceStatus_INSTANCE_STATUS_PENDING
	case types.InstanceStatusCreated:
		return generated.InstanceStatus_INSTANCE_STATUS_CREATED
	case types.InstanceStatusStarting:
		return generated.InstanceStatus_INSTANCE_STATUS_STARTING
	case types.InstanceStatusRunning:
		return generated.InstanceStatus_INSTANCE_STATUS_RUNNING
	case types.InstanceStatusStopped:
		return generated.InstanceStatus_INSTANCE_STATUS_STOPPED
	case types.InstanceStatusFailed:
		return generated.InstanceStatus_INSTANCE_STATUS_FAILED
	case types.InstanceStatusExited:
		return generated.InstanceStatus_INSTANCE_STATUS_EXITED
	case types.InstanceStatusDeleted:
		return generated.InstanceStatus_INSTANCE_STATUS_DELETED
	default:
		return generated.InstanceStatus_INSTANCE_STATUS_UNSPECIFIED
	}
}

// mergeInstanceStatus combines the orchestrator store status with a runtime
// runner observation (e.g. Docker container.State.Running). Store-owned
// transitional states must not be collapsed to Running just because the
// container process is up — readiness-gated instances stay Starting until
// the health controller promotes them.
func mergeInstanceStatus(stored, observed types.InstanceStatus) types.InstanceStatus {
	if stored == "" {
		return observed
	}
	if observed == "" {
		return stored
	}
	if instanceStatusStoreAuthoritative(stored) {
		// Container died while the store still reflects boot/teardown.
		switch observed {
		case types.InstanceStatusFailed, types.InstanceStatusStopped, types.InstanceStatusExited:
			return observed
		}
		return stored
	}
	return observed
}

func instanceStatusStoreAuthoritative(stored types.InstanceStatus) bool {
	switch stored {
	case types.InstanceStatusStarting,
		types.InstanceStatusPending,
		types.InstanceStatusCreated,
		types.InstanceStatusTerminating,
		types.InstanceStatusStalled,
		types.InstanceStatusDeleted,
		types.InstanceStatusFailed,
		types.InstanceStatusStopped:
		return true
	default:
		return false
	}
}

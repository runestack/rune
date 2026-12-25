package client

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// InstanceClient provides methods for interacting with instances on the Rune API server.
type InstanceClient struct {
	client *Client
	logger log.Logger
	inst   generated.InstanceServiceClient
}

// NewInstanceClient creates a new instance client.
func NewInstanceClient(client *Client) *InstanceClient {
	return &InstanceClient{
		client: client,
		logger: client.logger.WithComponent("instance-client"),
		inst:   generated.NewInstanceServiceClient(client.conn),
	}
}

// GetInstance retrieves an instance by ID.
func (i *InstanceClient) GetInstance(namespace, id string) (*types.Instance, error) {
	i.logger.Debug("Getting instance", log.Str("id", id), log.Str("namespace", namespace))

	// Create the gRPC request
	req := &generated.GetInstanceRequest{
		Id:        id,
		Namespace: namespace,
	}

	// Send the request to the API server
	ctx, cancel := i.client.Context()
	defer cancel()

	resp, err := i.inst.GetInstance(ctx, req)
	if err != nil {
		statusErr, ok := status.FromError(err)
		// "Not found" is an expected outcome, not an error worth shouting
		// about: the CLI target resolver probes GetInstance by id before
		// falling back to a by-name / short-id match. Servers older than the
		// NotFound mapping report a missing instance as Internal with a
		// "not found" message, so match on the message too — otherwise every
		// successful `rune exec <name>` prints a spurious ERROR line.
		if ok && (statusErr.Code() == codes.NotFound ||
			(statusErr.Code() == codes.Internal && strings.Contains(statusErr.Message(), "not found"))) {
			i.logger.Debug("Instance not found", log.Str("id", id), log.Str("namespace", namespace))
			return nil, fmt.Errorf("instance not found: %s/%s", namespace, id)
		}
		i.logger.Error("Failed to get instance", log.Err(err), log.Str("id", id))
		return nil, convertGRPCError("get instance", err)
	}

	// Check if the API returned an error status
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		err := fmt.Errorf("API error: %s", resp.Status.Message)
		i.logger.Error("Failed to get instance", log.Err(err), log.Str("id", id))
		return nil, err
	}

	// Convert the proto message to an instance
	instance, err := i.protoToInstance(resp.Instance)
	if err != nil {
		return nil, fmt.Errorf("failed to convert instance: %w", err)
	}

	return instance, nil
}

// ListInstances lists instances in a namespace with optional filtering.
func (i *InstanceClient) ListInstances(namespace, serviceID, labelSelector, fieldSelector string) ([]*types.Instance, error) {
	i.logger.Debug("Listing instances",
		log.Str("namespace", namespace),
		log.Str("serviceID", serviceID),
		log.Str("labelSelector", labelSelector),
		log.Str("fieldSelector", fieldSelector))

	// Create the gRPC request
	req := &generated.ListInstancesRequest{
		Namespace:     namespace,
		ServiceName:   serviceID,
		LabelSelector: make(map[string]string),
		FieldSelector: make(map[string]string),
	}

	// Parse label selector if provided
	if labelSelector != "" {
		labels, err := parseSelector(labelSelector)
		if err != nil {
			return nil, fmt.Errorf("invalid label selector: %w", err)
		}
		req.LabelSelector = labels
	}

	// Parse field selector if provided
	if fieldSelector != "" {
		fields, err := parseSelector(fieldSelector)
		if err != nil {
			return nil, fmt.Errorf("invalid field selector: %w", err)
		}
		req.FieldSelector = fields
	}

	// Send the request to the API server
	ctx, cancel := i.client.Context()
	defer cancel()

	resp, err := i.inst.ListInstances(ctx, req)
	if err != nil {
		i.logger.Error("Failed to list instances", log.Err(err), log.Str("namespace", namespace))
		return nil, convertGRPCError("list instances", err)
	}

	// Check if the API returned an error status
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		err := fmt.Errorf("API error: %s", resp.Status.Message)
		i.logger.Error("Failed to list instances", log.Err(err), log.Str("namespace", namespace))
		return nil, err
	}

	// Convert the proto messages to instances
	instances := make([]*types.Instance, 0, len(resp.Instances))
	for _, protoInstance := range resp.Instances {
		instance, err := i.protoToInstance(protoInstance)
		if err != nil {
			i.logger.Error("Failed to convert instance", log.Err(err))
			continue
		}
		instances = append(instances, instance)
	}

	return instances, nil
}

// StartInstance starts an instance.
func (i *InstanceClient) StartInstance(namespace, id string) error {
	i.logger.Debug("Starting instance", log.Str("id", id), log.Str("namespace", namespace))

	// Create the gRPC request
	req := &generated.InstanceActionRequest{
		Id: id,
	}

	// Send the request to the API server
	ctx, cancel := i.client.Context()
	defer cancel()

	resp, err := i.inst.StartInstance(ctx, req)
	if err != nil {
		statusErr, ok := status.FromError(err)
		if ok && statusErr.Code() == codes.NotFound {
			return fmt.Errorf("instance not found: %s/%s", namespace, id)
		}
		i.logger.Error("Failed to start instance", log.Err(err), log.Str("id", id))
		return convertGRPCError("start instance", err)
	}

	// Check if the API returned an error status
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		err := fmt.Errorf("API error: %s", resp.Status.Message)
		i.logger.Error("Failed to start instance", log.Err(err), log.Str("id", id))
		return err
	}

	return nil
}

// StopInstance stops an instance.
func (i *InstanceClient) StopInstance(namespace, id string, timeout time.Duration) error {
	i.logger.Debug("Stopping instance",
		log.Str("id", id),
		log.Str("namespace", namespace),
		log.Str("timeout", timeout.String()))

	// Create the gRPC request
	req := &generated.InstanceActionRequest{
		Id:             id,
		TimeoutSeconds: int32(timeout.Seconds()),
	}

	// Send the request to the API server
	ctx, cancel := i.client.Context()
	defer cancel()

	resp, err := i.inst.StopInstance(ctx, req)
	if err != nil {
		statusErr, ok := status.FromError(err)
		if ok && statusErr.Code() == codes.NotFound {
			return fmt.Errorf("instance not found: %s/%s", namespace, id)
		}
		i.logger.Error("Failed to stop instance", log.Err(err), log.Str("id", id))
		return convertGRPCError("stop instance", err)
	}

	// Check if the API returned an error status
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		err := fmt.Errorf("API error: %s", resp.Status.Message)
		i.logger.Error("Failed to stop instance", log.Err(err), log.Str("id", id))
		return err
	}

	return nil
}

// RestartInstance restarts an instance.
func (i *InstanceClient) RestartInstance(namespace, id string, timeout time.Duration) error {
	i.logger.Debug("Restarting instance",
		log.Str("id", id),
		log.Str("namespace", namespace),
		log.Str("timeout", timeout.String()))

	// Create the gRPC request
	req := &generated.InstanceActionRequest{
		Id:             id,
		TimeoutSeconds: int32(timeout.Seconds()),
	}

	// Send the request to the API server
	ctx, cancel := i.client.Context()
	defer cancel()

	resp, err := i.inst.RestartInstance(ctx, req)
	if err != nil {
		statusErr, ok := status.FromError(err)
		if ok && statusErr.Code() == codes.NotFound {
			return fmt.Errorf("instance not found: %s/%s", namespace, id)
		}
		i.logger.Error("Failed to restart instance", log.Err(err), log.Str("id", id))
		return convertGRPCError("restart instance", err)
	}

	// Check if the API returned an error status
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		err := fmt.Errorf("API error: %s", resp.Status.Message)
		i.logger.Error("Failed to restart instance", log.Err(err), log.Str("id", id))
		return err
	}

	return nil
}

// InstanceWatchEvent represents an instance change event
type InstanceWatchEvent struct {
	Instance  *types.Instance
	EventType string // "ADDED", "MODIFIED", "DELETED"
	Error     error
}

// WatchInstances polls for changes to instances until ctx ends or a poll fails,
// and then closes the channel. The first events are the instances there are.
func (i *InstanceClient) WatchInstances(ctx context.Context, namespace, serviceID, labelSelector, fieldSelector string) <-chan InstanceWatchEvent {
	i.logger.Debug("Watching instances",
		log.Str("namespace", namespace),
		log.Str("serviceID", serviceID),
		log.Str("labelSelector", labelSelector),
		log.Str("fieldSelector", fieldSelector))

	eventCh := make(chan InstanceWatchEvent)
	go func() {
		defer close(eventCh)
		ticker := time.NewTicker(instancePollInterval)
		defer ticker.Stop()

		var known []*types.Instance
		for {
			current, err := i.ListInstances(namespace, serviceID, labelSelector, fieldSelector)
			events := instanceChanges(known, current)
			if err != nil {
				events = []InstanceWatchEvent{{Error: err}}
			}
			for _, event := range events {
				select {
				case eventCh <- event:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
			known = current

			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return eventCh
}

const instancePollInterval = 2 * time.Second

// instanceChanges lists what happened between two polls.
func instanceChanges(before, now []*types.Instance) []InstanceWatchEvent {
	known := make(map[string]*types.Instance, len(before))
	for _, instance := range before {
		known[instance.ID] = instance
	}
	var events []InstanceWatchEvent
	for _, instance := range now {
		if prev, exists := known[instance.ID]; !exists {
			events = append(events, InstanceWatchEvent{Instance: instance, EventType: "ADDED"})
		} else if !instanceEquals(prev, instance) {
			events = append(events, InstanceWatchEvent{Instance: instance, EventType: "MODIFIED"})
		}
		delete(known, instance.ID)
	}
	for _, instance := range known {
		events = append(events, InstanceWatchEvent{Instance: instance, EventType: "DELETED"})
	}
	return events
}

// instanceEquals compares two instances to see if they're functionally equivalent
func instanceEquals(a, b *types.Instance) bool {
	if a == nil || b == nil {
		return a == b
	}

	return a.ID == b.ID &&
		a.Name == b.Name &&
		a.Namespace == b.Namespace &&
		a.ServiceID == b.ServiceID &&
		a.NodeID == b.NodeID &&
		a.Status == b.Status &&
		a.IP == b.IP &&
		a.IsReady() == b.IsReady()
}

// Helper function to convert a protobuf Instance message to a types.Instance.
// Lossy by design: the wire form carries no environment and no resolved secret
// mounts (see instance.proto `reserved 16`), so the result is a view, not a
// substitute for the stored record.
func (i *InstanceClient) protoToInstance(proto *generated.Instance) (*types.Instance, error) {
	if proto == nil {
		return nil, fmt.Errorf("proto instance is nil")
	}

	// Create a new Instance with basic fields
	instance := &types.Instance{
		ID:            proto.Id,
		Runner:        types.RunnerType(proto.Runner),
		Name:          proto.Name,
		Namespace:     proto.Namespace,
		ServiceID:     proto.ServiceId,
		ServiceName:   proto.ServiceName,
		NodeID:        proto.NodeId,
		IP:            proto.Ip,
		StatusMessage: proto.StatusMessage,
		ContainerID:   proto.ContainerId,
		PID:           int(proto.Pid),
		Labels:        proto.Labels,
		Metadata: &types.InstanceMetadata{
			ServiceGeneration: int64(proto.Metadata.Generation),
			RestartCount:      int(proto.Metadata.RestartCount),
			DeletionTimestamp: utils.ProtoStringToTimestamp(proto.Metadata.DeletionTimestamp),
		},
	}

	if proto.Resources != nil {
		instance.Resources = &types.Resources{}
		if proto.Resources.Cpu != nil {
			instance.Resources.CPU = types.ResourceLimit{
				Request: proto.Resources.Cpu.Request,
				Limit:   proto.Resources.Cpu.Limit,
			}
		}

		if proto.Resources.Memory != nil {
			instance.Resources.Memory = types.ResourceLimit{
				Request: proto.Resources.Memory.Request,
				Limit:   proto.Resources.Memory.Limit,
			}
		}
	}

	// Parse timestamps
	createdAt, err := parseTimestamp(proto.CreatedAt)
	if err != nil {
		i.logger.Warn("Failed to parse created_at timestamp",
			log.Str("instance", proto.Id),
			log.Str("timestamp", proto.CreatedAt),
			log.Err(err))
	} else {
		instance.CreatedAt = *createdAt
	}

	updatedAt, err := parseTimestamp(proto.UpdatedAt)
	if err != nil {
		i.logger.Warn("Failed to parse updated_at timestamp",
			log.Str("instance", proto.Id),
			log.Str("timestamp", proto.UpdatedAt),
			log.Err(err))
	} else {
		instance.UpdatedAt = *updatedAt
	}

	deletionTimestamp, err := parseTimestamp(proto.Metadata.DeletionTimestamp)
	if err != nil {
		i.logger.Warn("Failed to parse deletion timestamp",
			log.Str("instance", proto.Id),
			log.Str("timestamp", proto.Metadata.DeletionTimestamp),
			log.Err(err))
	} else {
		instance.Metadata.DeletionTimestamp = deletionTimestamp
	}

	// Failed-instance retention fields. FailedAt + FailureReason mark
	// a tombstoned container preserved for postmortem; the CLI uses
	// FailedAt != nil to distinguish tombstones from transient Failed
	// states behind `--show-failed`.
	if proto.FailedAt != "" {
		if t, perr := parseTimestamp(proto.FailedAt); perr == nil {
			instance.FailedAt = t
		} else {
			i.logger.Warn("Failed to parse failed_at timestamp",
				log.Str("instance", proto.Id),
				log.Str("timestamp", proto.FailedAt),
				log.Err(perr))
		}
	}
	instance.FailureReason = proto.FailureReason
	instance.Ready = proto.Ready
	if proto.ReadyChangedAt != "" {
		if t, perr := parseTimestamp(proto.ReadyChangedAt); perr == nil {
			instance.ReadyChangedAt = t
		}
	}

	instance.Status = InstanceStatusFromProto(proto.Status)

	// Convert resources
	if proto.Resources != nil {
		instance.Resources = &types.Resources{}

		if proto.Resources.Cpu != nil {
			instance.Resources.CPU = types.ResourceLimit{
				Request: proto.Resources.Cpu.Request,
				Limit:   proto.Resources.Cpu.Limit,
			}
		}

		if proto.Resources.Memory != nil {
			instance.Resources.Memory = types.ResourceLimit{
				Request: proto.Resources.Memory.Request,
				Limit:   proto.Resources.Memory.Limit,
			}
		}
	}

	return instance, nil
}

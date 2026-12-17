package types

import (
	"slices"
	"time"
)

// DeletionOperationStatus represents the status of a deletion operation
type DeletionOperationStatus string

const (
	// DeletionOperationStatusInitializing indicates the operation is being set up
	DeletionOperationStatusInitializing DeletionOperationStatus = "initializing"

	// DeletionOperationStatusDeletingInstances indicates instances are being deleted
	DeletionOperationStatusDeletingInstances DeletionOperationStatus = "deleting-instances"

	// DeletionOperationStatusRunningFinalizers indicates finalizers are executing
	DeletionOperationStatusRunningFinalizers DeletionOperationStatus = "running-finalizers"

	// DeletionOperationStatusCompleted indicates the operation completed successfully
	DeletionOperationStatusCompleted DeletionOperationStatus = "completed"

	// DeletionOperationStatusFailed indicates the operation failed
	DeletionOperationStatusFailed DeletionOperationStatus = "failed"
)

// FinalizerType represents the type of cleanup operation
type FinalizerType string

const (
	// Resource cleanup finalizers
	FinalizerTypeVolumeCleanup FinalizerType = "volume-cleanup"
	// FinalizerTypeVolumeRelease takes the place of volume-cleanup if the
	// volumes are to be kept: it only unbinds them.
	FinalizerTypeVolumeRelease  FinalizerType = "volume-release"
	FinalizerTypeNetworkCleanup FinalizerType = "network-cleanup"
	FinalizerTypeSecretCleanup  FinalizerType = "secret-cleanup"
	FinalizerTypeConfigCleanup  FinalizerType = "config-cleanup"

	// Service-related finalizers
	FinalizerTypeServiceDeregister   FinalizerType = "service-deregister"
	FinalizerTypeLoadBalancerCleanup FinalizerType = "load-balancer-cleanup"

	// Instance-related finalizers
	FinalizerTypeInstanceCleanup FinalizerType = "instance-cleanup"
	FinalizerTypeProcessCleanup  FinalizerType = "process-cleanup"
)

// FinalizerStatus represents the status of a finalizer
type FinalizerStatus string

const (
	FinalizerStatusPending   FinalizerStatus = "pending"
	FinalizerStatusRunning   FinalizerStatus = "running"
	FinalizerStatusCompleted FinalizerStatus = "completed"
	FinalizerStatusFailed    FinalizerStatus = "failed"
)

// FinalizerDependency represents a dependency between finalizers
type FinalizerDependency struct {
	// The type of finalizer that must complete before this one
	DependsOn FinalizerType `json:"depends_on"`

	// Whether the dependency is required (true) or optional (false)
	Required bool `json:"required"`
}

// Finalizer represents a cleanup operation that must complete before deletion
type Finalizer struct {
	// Unique identifier for the finalizer
	ID string `json:"id"`

	// Type of finalizer
	Type FinalizerType `json:"type"`

	// Status of the finalizer
	Status FinalizerStatus `json:"status"`

	// Error message if finalizer failed
	Error string `json:"error,omitempty"`

	// Dependencies this finalizer has on other finalizers
	Dependencies []FinalizerDependency `json:"dependencies,omitempty"`

	// Timestamps
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// DeletionOperation represents a deletion operation for a service
type DeletionOperation struct {
	// Unique identifier for the operation
	ID string `json:"id"`

	// Namespace the service belongs to
	Namespace string `json:"namespace"`

	// Name of the service being deleted
	ServiceName string `json:"service_name"`

	// Total number of instances to delete
	TotalInstances int `json:"total_instances"`

	// Number of instances deleted so far
	DeletedInstances int `json:"deleted_instances"`

	// Number of failed instance deletions
	FailedInstances int `json:"failed_instances"`

	// Time the operation started
	StartTime time.Time `json:"start_time"`

	// Time the operation ended (if completed/failed/cancelled)
	EndTime *time.Time `json:"end_time,omitempty"`

	// Current status of the operation (combines previous status and phase)
	Status DeletionOperationStatus `json:"status"`

	// Whether this is a dry run operation
	DryRun bool `json:"dry_run"`

	// Reason for failure/cancellation if applicable
	FailureReason string `json:"failure_reason,omitempty"`

	// List of pending cleanup operations
	PendingOperations []string `json:"pending_operations,omitempty"`

	// Estimated completion time
	EstimatedCompletion *time.Time `json:"estimated_completion,omitempty"`

	// Finalizers that need to complete before deletion (ordered by execution)
	Finalizers []Finalizer `json:"finalizers,omitempty"`
}

// DeletionRequest represents a request to delete a service
type DeletionRequest struct {
	// Namespace of the service
	Namespace string `json:"namespace"`

	// Name of the service
	Name string `json:"name"`

	// Force deletion without confirmation
	Force bool `json:"force"`

	// Timeout for graceful shutdown
	TimeoutSeconds int32 `json:"timeout_seconds"`

	// Detach and return immediately
	Detach bool `json:"detach"`

	// Dry run mode
	DryRun bool `json:"dry_run"`

	// Grace period for graceful shutdown
	GracePeriod int32 `json:"grace_period"`

	// Immediate deletion without graceful shutdown
	Now bool `json:"now"`

	// Don't error if service doesn't exist
	IgnoreNotFound bool `json:"ignore_not_found"`

	// Optional finalizers to run
	Finalizers []string `json:"finalizers,omitempty"`

	// AbandonFinalizers clears the remaining finalizers of a service that is
	// already being deleted. Rejected for a service that is not.
	AbandonFinalizers bool `json:"abandon_finalizers,omitempty"`

	// KeepVolumes leaves the volumes the service made from a claimTemplate, with
	// their data, whatever their reclaim policy says.
	KeepVolumes bool `json:"keep_volumes,omitempty"`

	// Precondition, when set, must accept the service as stored for it to be
	// marked for deletion. It runs inside the write that marks it, so it also
	// sees a change made since the caller read the service; its error aborts
	// the delete and nothing is written. In-process callers only: the API
	// never sets it.
	Precondition func(*Service) error `json:"-"`
}

// DeletionResponse represents the response from a deletion request
type DeletionResponse struct {
	// ID of the deletion operation
	DeletionID string `json:"deletion_id"`

	// Status of the deletion
	Status string `json:"status"`

	// Warning messages
	Warnings []string `json:"warnings,omitempty"`

	// Error messages
	Errors []string `json:"errors,omitempty"`

	// Whether cleanup was partial
	PartialCleanup bool `json:"partial_cleanup"`

	// Finalizers that will be executed
	Finalizers []Finalizer `json:"finalizers,omitempty"`

	// AlreadyDeleting reports that the service was already marked for
	// deletion when this request reached it, so this request started nothing.
	AlreadyDeleting bool `json:"already_deleting,omitempty"`

	// VolumesAtRisk reports that KeepVolumes came when the teardown may
	// already have deleted the service's volumes, or be doing so. If Finalizers
	// has no volume-release, an earlier request may have kept them.
	VolumesAtRisk bool `json:"volumes_at_risk,omitempty"`
}

// VolumesPastKeeping reports whether the teardown of s may already have deleted
// the volumes s made from a claimTemplate, or be doing so. It is certain not to
// only while volume-cleanup isn't the next step: the reconciler runs one step
// per read of the record.
func VolumesPastKeeping(s *Service) bool {
	if s.Metadata == nil || s.Metadata.DeletionTimestamp == nil || !s.HasClaimTemplateVolume() {
		return false
	}
	steps := s.Metadata.Finalizers
	return !slices.Contains(steps, FinalizerTypeVolumeRelease) && slices.Index(steps, FinalizerTypeVolumeCleanup) <= 0
}

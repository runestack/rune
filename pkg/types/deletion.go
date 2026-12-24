package types

import (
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

// Finished reports whether the operation has ended, either way.
func (s DeletionOperationStatus) Finished() bool {
	return s == DeletionOperationStatusCompleted || s == DeletionOperationStatusFailed
}

// FinalizerType represents the type of cleanup operation
type FinalizerType string

const (
	// Resource cleanup finalizers
	FinalizerTypeVolumeCleanup FinalizerType = "volume-cleanup"
	// FinalizerTypeVolumeRelease takes the place of volume-cleanup if the
	// volumes are to be kept: it marks and unbinds them.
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

	// ID of the service being deleted. Another service can take the name
	// afterwards. Empty on operations stored before it was recorded.
	ServiceID string `json:"service_id,omitempty"`

	// Requested is the service's DeletionRequested, copied here because the
	// service's own record goes away.
	Requested bool `json:"requested,omitempty"`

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

	// KeepVolumes keeps the volumes that the service made from a claimTemplate.
	// In-process callers only.
	KeepVolumes bool `json:"-"`

	// Precondition, when set, must accept the service as stored for it to be
	// marked for deletion. It runs inside the write that marks it, so it also
	// sees a change made since the caller read the service; its error aborts
	// the delete and nothing is written. In-process callers only: the API
	// never sets it.
	Precondition func(*Service) error `json:"-"`

	// ByCast marks a delete made by a cast, which its rollback may undo.
	// Anyone else's delete, an uninstall's included, stands. In-process
	// callers only, like Precondition.
	ByCast bool `json:"-"`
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
}

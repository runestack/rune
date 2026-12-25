package types

import "time"

// EventLevel is the severity of a resource Event.
type EventLevel string

const (
	// EventLevelInfo marks a normal lifecycle transition.
	EventLevelInfo EventLevel = "INFO"
	// EventLevelWarn marks a recoverable or retrying condition.
	EventLevelWarn EventLevel = "WARN"
	// EventLevelError marks a failure.
	EventLevelError EventLevel = "ERR"
)

// Reasons of warnings that an instance has to be replaced. All other events
// about failed instances are errors.
const (
	EventReasonInstanceLost = "InstanceLost"
	// EventReasonInstanceStoppedWhileDown is for containers that ended while
	// runed was down, as all do in a reboot; a crash in that time looks the same.
	// Docker restarting while runed runs is not told apart from a crash.
	EventReasonInstanceStoppedWhileDown = "InstanceStoppedWhileDown"
)

// Event is one entry in a resource's time-ordered diagnostic trail
// (RUNE-126 Phase 2). Controllers emit an Event on every state
// transition and reconcile error; the EventRecorder folds, persists
// and serves them. Events are observability, not consensus state —
// they are node-local and never routed through OrderedLog/Raft.
//
// See RUNE-126 §5.
type Event struct {
	// ID is the stable identifier "<kind>/<name>/<seq>", with the Seq of the
	// first occurrence.
	// It is the idempotency key for server-side dedup at any consumer.
	ID string `json:"id" yaml:"id"`

	// Seq is a node-global monotonic sequence number. It lets an
	// external consumer track delivery progress with a single cursor
	// (see EventLog.ListSince) instead of a per-resource map. An event that
	// repeats gets a new one and keeps its ID.
	Seq int64 `json:"seq" yaml:"seq"`

	// Namespace / Kind / Name identify the resource the event is about.
	// Kind is "Instance" | "Service" | "Volume" | "Node".
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
	Kind      string `json:"kind" yaml:"kind"`
	Name      string `json:"name" yaml:"name"`

	// UID ties the event to a specific incarnation of the resource
	// (e.g. one instance UUID), so `describe --previous` can separate
	// a dead incarnation's events from the live one's.
	UID string `json:"uid,omitempty" yaml:"uid,omitempty"`

	// Level is the event severity.
	Level EventLevel `json:"level" yaml:"level"`

	// Reason is the machine-readable slug (e.g. "VolumeNotReady").
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`

	// Message is the human-readable sentence.
	Message string `json:"message" yaml:"message"`

	// FirstSeen / LastSeen bound the fold window: an event identical to
	// the most recent one for its resource (same Reason+Message+UID)
	// bumps LastSeen and Count instead of appending a new record.
	FirstSeen time.Time `json:"firstSeen" yaml:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen" yaml:"lastSeen"`

	// Count is how many times the folded event has occurred (>=1).
	Count int `json:"count" yaml:"count"`

	// Service is the name of the service an Instance or Service event is about.
	Service string `json:"service,omitempty" yaml:"service,omitempty"`

	// TemplateGeneration is the service's template generation that the instance
	// was created from, 0 if unknown. It tells a crash of the old version from
	// one of the new.
	TemplateGeneration int64 `json:"templateGeneration,omitempty" yaml:"templateGeneration,omitempty"`

	// ExitCode is how the instance's container or process ended, nil if unknown
	// or not applicable.
	ExitCode *int32 `json:"exitCode,omitempty" yaml:"exitCode,omitempty"`
}

// IsInstanceFailure reports whether e says why an instance failed. Whoever may
// list instances may read these events, so adding to them is a decision about
// access.
func (e *Event) IsInstanceFailure() bool {
	return e.Kind == "Instance" && (e.Level == EventLevelError ||
		e.Reason == EventReasonInstanceLost || e.Reason == EventReasonInstanceStoppedWhileDown)
}

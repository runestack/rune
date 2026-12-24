// Package wiring holds the orchestrator's inbound seams — what the runed
// agent supplies before the orchestrator starts. They live here, not in the
// instance package, so internal/agent/* implements them without importing
// instance-lifecycle API, and not in the orchestrator package because the
// instance controller consumes them (which would cycle).
package wiring

import (
	"context"

	"github.com/runestack/rune/pkg/types"
)

// Node is everything about this node that creating an instance depends on.
// Orchestrator.Start takes it, and nothing can be added afterwards: the
// first reconcile creates containers, and a container keeps the settings it
// was created with. If a container comes to need something else from the
// node, it belongs here, not in a setter called later.
//
// The zero value is a node with no data plane, which is what in-process
// tests want.
type Node struct {
	// ID keys what this node owns: volume bindings and published endpoints.
	// Without it the orchestrator binds no volumes.
	ID string

	// Publisher receives endpoint changes. Nil publishes nothing.
	Publisher EndpointPublisher

	// Mounts reports where the agent mounted a volume. With nil, a volume's
	// handle is used as its path, which is right only for local drivers.
	Mounts MountResolver

	// DNSServers are the resolver addresses given to every container, and
	// DNSSearch the search domains added after the instance's own. With no
	// servers, containers get the host's resolver and cannot look up
	// services.
	DNSServers []string
	DNSSearch  []string
}

// MountResolver is the orchestrator-side surface of the agent's
// volumes Subsystem. The runed agent supplies an implementation
// backed by internal/agent/volumes.Subsystem.
type MountResolver interface {
	// MountTargetFor returns the host-side mount target on this node for
	// the volume with this Volume.MountKey(), plus a presence flag. A false
	// return means the subsystem has not (yet) mounted the volume locally;
	// callers should treat this as a transient "not ready" condition.
	MountTargetFor(mountKey string) (string, bool)
}

// MountErrorReporter is an optional companion to MountResolver that explains
// WHY a volume is not mounted. Without it, an instance blocked on storage only
// ever reported "not yet mounted (will retry)", which reads as a benign
// transient. In practice an expired cloud credential once stranded volumes
// that were attached and mounted the whole time, with the real HTTP 401
// visible only in the agent's startup log — undiagnosable from the CLI.
// Implementations return the most recent bring-up failure for the volume.
type MountErrorReporter interface {
	MountErrorFor(mountKey string) (string, bool)
}

// EndpointPublisher is the orchestrator-side surface of the
// networking data plane. The runed agent supplies an implementation
// backed by pkg/networking/endpoints + pkg/networking/localinstances.
type EndpointPublisher interface {
	// PublishService re-publishes the full Endpoint set for a service.
	// `endpoints` may be empty (the service has no running instances)
	// in which case the publisher should clear/Delete.
	PublishService(ctx context.Context, service *types.Service, endpoints []types.Endpoint) error
	// PublishLocalInstances re-publishes the per-node identity table
	// for `nodeID` so that policy enforcement can map source IPs back
	// to a service identity.
	PublishLocalInstances(ctx context.Context, nodeID string, table map[string]types.InstanceIdentity) error
}

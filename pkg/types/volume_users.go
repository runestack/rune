package types

import (
	"fmt"
	"strings"
)

// VolumeUsers returns the instances, other than the one with ID excludeID,
// that may have a running container using vol where it is mounted: any
// whose recorded mounts include it, and the one its claim names unless its
// recorded mounts leave it out. Only the agent on BoundNode mounts a
// volume, so only instances there count (one with no node recorded is
// assumed to be there); one recorded elsewhere lost the volume when the
// binding left, and an unbound volume has no users.
//
// instances should span every namespace, since a claim can reach across
// them. A claim is "<ns>/<instance name>"; anything else (a claim-template
// row is created with "<service>/<mount>/<ordinal>") names no instance.
//
// The instance binder, `rune volume detach` and service teardown all decide
// with this, so what one treats as in use the others do too.
func VolumeUsers(vol Volume, instances []Instance, excludeID string) []Instance {
	if vol.BoundNode == "" {
		return nil
	}
	claimNS, claimName, ok := strings.Cut(vol.BoundClaim, "/")
	if !ok || claimNS == "" || claimName == "" || strings.Contains(claimName, "/") {
		claimNS, claimName = "", ""
	}
	var users []Instance
	for _, in := range instances {
		if (excludeID != "" && in.ID == excludeID) || !InstanceMayRun(in.Status) ||
			(in.NodeID != "" && in.NodeID != vol.BoundNode) {
			continue
		}
		claimed := claimName != "" && in.Name == claimName && NS(in.Namespace) == NS(claimNS)
		_, mounts := VolumeMountOf(in, vol)
		// The claim can outlive the instance's use of the volume (a
		// stable-name slot whose service dropped the mount); recorded
		// mounts without it settle that. Unrecorded ones may still be.
		recordedWithout := !mounts && in.Metadata != nil && len(in.Metadata.VolumeMounts) > 0
		if (claimed && !recordedWithout) || mounts {
			users = append(users, in)
		}
	}
	return users
}

// NeedsVolume reports whether s mounts v, also while it has no instance that
// does: a service that is paused, failed or scaled to 0 comes back for its data.
// One that is being deleted needs nothing.
func (s *Service) NeedsVolume(v *Volume) bool {
	if s.Metadata != nil && s.Metadata.DeletionTimestamp != nil {
		return false
	}
	for _, m := range s.Volumes {
		if m.Claim == nil {
			continue
		}
		if ns, name := m.Claim.Volume(s.Namespace); NS(ns) == NS(v.Namespace) && name == v.Name {
			return true
		}
	}
	return NS(s.Namespace) == NS(v.Namespace) && s.TemplateAtAnyScale(v.Name) != nil
}

// InstanceMayRun reports whether an instance in this status may have a
// container running, or be about to start one. Unknown statuses count as
// running.
func InstanceMayRun(status InstanceStatus) bool {
	switch status {
	case InstanceStatusFailed, InstanceStatusStopped, InstanceStatusExited,
		InstanceStatusStalled, InstanceStatusDeleted:
		return false
	}
	return true
}

// VolumeMountOf reports whether in's recorded mounts include vol, and
// whether every such mount is read-only.
func VolumeMountOf(in Instance, vol Volume) (readOnly, found bool) {
	if in.Metadata == nil {
		return false, false
	}
	readOnly = true
	for _, m := range in.Metadata.VolumeMounts {
		ns := m.VolumeNamespace
		if ns == "" {
			ns = in.Namespace
		}
		if m.VolumeName == vol.Name && NS(ns) == NS(vol.Namespace) {
			found = true
			readOnly = readOnly && m.ReadOnly
		}
	}
	return readOnly && found, found
}

// VolumeHolder returns the user that stops an instance on nodeID from using
// vol with a mount that is readOnly or not, or nil if it may. users comes
// from VolumeUsers. Taking the binding from another node unmounts the
// volume under its users there; on the bound node, a ReadWriteOnce volume
// has one writer.
func VolumeHolder(vol Volume, users []Instance, nodeID string, readOnly bool) *Instance {
	if len(users) == 0 {
		return nil
	}
	if vol.BoundNode != nodeID {
		return &users[0]
	}
	if readOnly || vol.AccessMode == AccessModeRWX || vol.AccessMode == AccessModeROX {
		return nil
	}
	for i := range users {
		if instanceWritesVolume(users[i], vol) {
			return &users[i]
		}
	}
	return nil
}

// instanceWritesVolume reports whether in may write vol. An instance whose
// mounts are not recorded yet counts as a writer.
func instanceWritesVolume(in Instance, vol Volume) bool {
	readOnly, found := VolumeMountOf(in, vol)
	return !found || !readOnly
}

// VolumeInUseError explains why holder stops an instance on nodeID from
// using vol, and what the operator can do.
func VolumeInUseError(vol Volume, holder Instance, nodeID string) error {
	mode := vol.AccessMode
	if mode == "" {
		mode = AccessModeRWO
	}
	node := vol.BoundNode
	msg := fmt.Sprintf("volume %s/%s is in use by instance %s/%s (%s) on node %s",
		vol.Namespace, vol.Name, NS(holder.Namespace), holder.Name, holder.Status, node)
	if node == nodeID {
		return fmt.Errorf("%s: the volume is %s, so only one instance may write it", msg, mode)
	}
	if mode == AccessModeRWX || mode == AccessModeROX {
		msg += fmt.Sprintf(": a %s volume is shared only on the node it is bound to", mode)
	} else {
		msg += fmt.Sprintf(": the volume is %s", mode)
	}
	return fmt.Errorf("%s. If node %s is lost, run `rune volume detach %s -n %s --force` once that node is gone, "+
		"then `rune restart` this service if its instance has stalled",
		msg, node, vol.Name, vol.Namespace)
}

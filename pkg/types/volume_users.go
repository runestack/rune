package types

import "strings"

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

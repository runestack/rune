// Package types — Volume resource definitions for the storage subsystem.
//
// Introduced in RUNE-069.
package types

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
)

// AccessMode describes how a Volume may be mounted by attached instances.
type AccessMode string

const (
	// AccessModeRWO allows read/write by a single instance at a time.
	AccessModeRWO AccessMode = "ReadWriteOnce"
	// AccessModeROX allows read-only mount by many instances simultaneously.
	AccessModeROX AccessMode = "ReadOnlyMany"
	// AccessModeRWX allows read/write by many instances simultaneously.
	// Only honoured by drivers whose Capabilities advertise it (NFS, etc.).
	AccessModeRWX AccessMode = "ReadWriteMany"
)

// ReclaimPolicy controls what happens to the underlying storage when the
// owning Volume (or owning Service for claimTemplate-created volumes) is
// deleted. See RUNE-069 §7 for trigger semantics; reclaim never fires on
// instance death.
type ReclaimPolicy string

const (
	// ReclaimPolicyRetain leaves the underlying storage in place; the Volume
	// resource is removed but data is preserved for manual recovery.
	ReclaimPolicyRetain ReclaimPolicy = "retain"
	// ReclaimPolicyDelete asks the driver to destroy the underlying storage
	// when the Volume is reclaimed.
	ReclaimPolicyDelete ReclaimPolicy = "delete"
)

// VolumeStatus is the lifecycle phase of a Volume resource.
type VolumeStatus string

const (
	VolumeStatusPending      VolumeStatus = "Pending"
	VolumeStatusProvisioning VolumeStatus = "Provisioning"
	VolumeStatusAvailable    VolumeStatus = "Available"
	VolumeStatusBound        VolumeStatus = "Bound"
	VolumeStatusReleased     VolumeStatus = "Released"
	VolumeStatusStalled      VolumeStatus = "Stalled"
	VolumeStatusFailed       VolumeStatus = "Failed"
)

// Volume is a namespace-scoped persistent storage resource managed by a
// Driver. Stored under volumes/<ns>/<name> in the local store.
type Volume struct {
	NamespacedResource `json:"-" yaml:"-"`

	// Unique identifier for the volume.
	ID string `json:"id" yaml:"id"`

	// DNS-1123 unique name within the namespace.
	Name string `json:"name" yaml:"name"`

	// Namespace the volume belongs to.
	Namespace string `json:"namespace" yaml:"namespace"`

	// Labels attached to the volume for organization.
	Labels map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`

	// OwnedBy is the system ownership stamp set when a runeset release manages
	// this volume. See _docs/plugins/RUNESET_STATEFUL_RELEASES.md.
	OwnedBy *OwnedBy `json:"ownedBy,omitempty" yaml:"ownedBy,omitempty"`

	// StorageClassName references the StorageClass used to provision this
	// volume. The class's driver, parameters, reclaimPolicy and
	// allowedTopologies are inherited unless overridden on the Volume.
	StorageClassName string `json:"storageClassName" yaml:"storageClassName"`

	// Size as a human-readable string (e.g. "10Gi"). Validation lives in the
	// API server / cast linter.
	Size string `json:"size" yaml:"size"`

	// AccessMode requested by the workload. Must be in the driver's
	// Capabilities.AccessModes.
	AccessMode AccessMode `json:"accessMode" yaml:"accessMode"`

	// ReclaimPolicy overrides the inherited StorageClass policy for this
	// volume only. Empty defers to the StorageClass.
	ReclaimPolicy ReclaimPolicy `json:"reclaimPolicy,omitempty" yaml:"reclaimPolicy,omitempty"`

	// Kept is set while the volume is kept on purpose, e.g. by 'rune release
	// delete --keep-volumes': until a cast that uses it is deployed, or someone
	// deletes it by name. Whatever else deletes volumes leaves it alone.
	Kept *VolumeKept `json:"kept,omitempty" yaml:"kept,omitempty"`

	// Parameters are driver-specific overrides merged on top of
	// StorageClass.Parameters. Example: hostPath for the local-host driver.
	Parameters map[string]string `json:"parameters,omitempty" yaml:"parameters,omitempty"`

	// DriverParameters is a controller-owned snapshot of
	// `mergeParameters(StorageClass.Parameters, Volume.Parameters)`
	// captured at successful Provision time. The reclaim path
	// (Delete) and the node agent (Detach, Unmount) consult it when
	// the live StorageClass has been deleted before its volumes —
	// drivers like do-volume need region / auth references for those
	// calls and would otherwise have nothing to work from.
	//
	// Always controller-managed; users SHOULD NOT set this in cast
	// files. Excluded from secret-bearing fields per design — secret
	// references survive here but their resolved values do not. See
	// RUNE-200 PR 2.
	DriverParameters map[string]string `json:"driverParameters,omitempty" yaml:"driverParameters,omitempty"`

	// SnapshotSchedule, when set, instructs the controller to create
	// scheduled snapshots via the worker pool.
	SnapshotSchedule *SnapshotSchedule `json:"snapshotSchedule,omitempty" yaml:"snapshotSchedule,omitempty"`

	// Handle is the driver-populated opaque identifier returned by Provision.
	// The controller treats it as a string; the owning driver re-parses it.
	Handle string `json:"handle,omitempty" yaml:"handle,omitempty"`

	// UsedBytes / CapacityBytes are live usage figures attached by the API
	// read path from drivers that implement the UsageReporter capability.
	// TRANSIENT: excluded from store serialization (json/yaml "-") so stale
	// samples are never persisted. 0 means unknown.
	UsedBytes     uint64 `json:"-" yaml:"-"`
	CapacityBytes uint64 `json:"-" yaml:"-"`

	// OwnerService is set on volumes auto-created from a claimTemplate so the
	// controller knows whose deletion may trigger reclaim.
	// Format: "<namespace>/<service-name>".
	OwnerService string `json:"ownerService,omitempty" yaml:"ownerService,omitempty"`

	// BoundNode is the node where the volume is currently attached, if any.
	BoundNode string `json:"boundNode,omitempty" yaml:"boundNode,omitempty"`

	// BoundClaim records what the volume is bound to. Format:
	// "<service>/<mountName>[/<ordinal>]".
	BoundClaim string `json:"boundClaim,omitempty" yaml:"boundClaim,omitempty"`

	// Status is the lifecycle phase. Controller-managed.
	Status VolumeStatus `json:"status" yaml:"status"`

	// StatusReason is a short machine-readable code explaining the status
	// (e.g. "HostPathMissing", "ProvisionTimeout"). Named to match
	// Service/Instance/Node StatusReason so `rune describe` reads one
	// field across every resource type.
	StatusReason string `json:"statusReason,omitempty" yaml:"statusReason,omitempty"`

	// Message is a human-readable description of the status.
	Message string `json:"message,omitempty" yaml:"message,omitempty"`

	// InitializedFor records when a service's init steps all finished on
	// this volume, by "<namespace>/<service ID>:<directory>", so that the
	// freshVolume ones don't run there again. The key without a directory is
	// for older versions, which know no other and would run the steps. Its time
	// is zero if nothing was initialized, only skipped or refused.
	//
	// "<namespace>/<service ID>#<file>" records that the file of a fileMissing
	// step was there, or that all steps finished, and with " by <step>" that
	// only this one did.
	InitializedFor map[string]time.Time `json:"initializedFor,omitempty" yaml:"initializedFor,omitempty"`

	// InitReported holds, under the keys of InitializedFor, the init steps that
	// need no warning if they are skipped again: the service has started since.
	InitReported map[string][]string `json:"initReported,omitempty" yaml:"initReported,omitempty"`

	// Initializing holds, by "<namespace>/<service name>", what a service's
	// init steps have begun on this volume and not finished.
	Initializing map[string]VolumeInit `json:"initializing,omitempty" yaml:"initializing,omitempty"`

	// Creation timestamp.
	CreatedAt time.Time `json:"createdAt" yaml:"createdAt"`

	// Last update timestamp.
	UpdatedAt time.Time `json:"updatedAt" yaml:"updatedAt"`
}

// VolumeKept is the mark on a volume that is kept.
type VolumeKept struct {
	Since time.Time `json:"since" yaml:"since"`

	// ReclaimPolicy is the volume's own, which applies again without the mark.
	// With it, Volume.ReclaimPolicy is retain, for versions that don't know the
	// mark.
	ReclaimPolicy ReclaimPolicy `json:"reclaimPolicy,omitempty" yaml:"reclaimPolicy,omitempty"`

	// Leftover says that nobody asked for the mark: Rune set it, because the
	// volume has data from before the cast that uses it, or because of Needed. The
	// next deployed cast that makes or declares the volume ends it, without asking.
	Leftover bool `json:"leftover,omitempty" yaml:"leftover,omitempty"`

	// Needed says that a Leftover volume would have been deleted, but a service
	// needed it.
	Needed bool `json:"needed,omitempty" yaml:"needed,omitempty"`

	// Found says that the storage was there before the volume, so nobody has said
	// yet that it may be deleted. With ReclaimPolicy delete, no cast ends such a
	// Leftover mark, as the same file would delete the data later on.
	Found bool `json:"found,omitempty" yaml:"found,omitempty"`
}

// Stays reports whether a deployed cast leaves the mark.
func (k *VolumeKept) Stays() bool { return k.Found && k.ReclaimPolicy == ReclaimPolicyDelete }

// SinceText is Since as messages give it.
func (k *VolumeKept) SinceText() string { return k.Since.UTC().Format("2006-01-02 15:04 UTC") }

// Why completes "volume x is kept".
func (k *VolumeKept) Why() string {
	switch {
	case k.Needed:
		return "since " + k.SinceText() + ", as another service needed it"
	case k.Leftover:
		return "since " + k.SinceText() + ", as it has data from before"
	}
	return "on purpose since " + k.SinceText()
}

// KeptText describes v, which is kept, in a list: its size, as that is what
// keeping costs, and why it is kept.
func (v *Volume) KeptText() string {
	if v.Size == "" {
		return "kept " + v.Kept.Why()
	}
	return v.Size + ", kept " + v.Kept.Why()
}

// Keep marks v as kept on purpose, also one that Rune has marked by itself, and
// reports whether it wasn't already.
func (v *Volume) Keep(at time.Time) bool {
	if v.Kept != nil {
		changed := v.Kept.Leftover
		v.Kept.Leftover, v.Kept.Needed, v.Kept.Found = false, false, false
		if changed {
			v.UpdatedAt = at
		}
		return changed
	}
	v.Kept = &VolumeKept{Since: at, ReclaimPolicy: v.ReclaimPolicy}
	v.ReclaimPolicy = ReclaimPolicyRetain
	if v.Status == VolumeStatusReleased { // about to be deleted, which the mark stops
		v.Status = VolumeStatusPending
		if v.Handle != "" {
			v.Status = VolumeStatusAvailable
		}
		v.StatusReason, v.Message = "", ""
	}
	v.UpdatedAt = at
	return true
}

// EndKeep removes the mark, after which the volume's own reclaim policy applies.
func (v *Volume) EndKeep() {
	if v.Kept != nil {
		v.ReclaimPolicy, v.Kept = v.Kept.ReclaimPolicy, nil
	}
}

// TakeRetain makes retain v's own reclaim policy if t says so. Never the other
// way: a template's delete isn't about data that was there before.
func (v *Volume) TakeRetain(t *VolumeClaimTemplate) {
	if t == nil || cmp.Or(t.ReclaimPolicy, ReclaimPolicyRetain) != ReclaimPolicyRetain {
		return
	}
	v.ReclaimPolicy = ReclaimPolicyRetain
	if v.Kept != nil {
		v.Kept.ReclaimPolicy = ReclaimPolicyRetain
	}
}

// OwnReclaimPolicy is the reclaim policy that v has without the mark.
func (v *Volume) OwnReclaimPolicy() ReclaimPolicy {
	if v.Kept != nil {
		return v.Kept.ReclaimPolicy
	}
	return v.ReclaimPolicy
}

// MadeBy reports whether the service ("namespace/name") made v from a
// claimTemplate, so that v goes with it. One that a release has declared since
// goes with that release instead.
func (v *Volume) MadeBy(service string) bool {
	return v.OwnerService == service && v.OwnedBy == nil
}

// TemplateFor returns the claimTemplate that a replica of s has the volume of
// that name from, or nil.
func (s *Service) TemplateFor(volume string) *VolumeClaimTemplate {
	tmpl, ordinal := s.templateOf(volume)
	if ordinal >= s.Scale {
		return nil
	}
	return tmpl
}

// TemplateAtAnyScale is TemplateFor, also for replicas that s doesn't have now.
func (s *Service) TemplateAtAnyScale(volume string) *VolumeClaimTemplate {
	tmpl, _ := s.templateOf(volume)
	return tmpl
}

func (s *Service) templateOf(volume string) (*VolumeClaimTemplate, int) {
	for _, m := range s.Volumes {
		if i, ok := ClaimTemplateOrdinal(volume, m.Name, s.Name); ok && m.ClaimTemplate != nil {
			return m.ClaimTemplate, i
		}
	}
	return nil, 0
}

// ClaimTemplateOrdinal returns which replica of service the volume is for, if it
// has the name that ClaimTemplateVolumeName gives for mount.
func ClaimTemplateOrdinal(volume, mount, service string) (int, bool) {
	ordinal, ok := strings.CutPrefix(volume, mount+"-"+service+"-")
	i, err := strconv.Atoi(ordinal)
	return i, ok && err == nil && i >= 0 && ClaimTemplateVolumeName(mount, service, i) == volume
}

// ClaimTemplateVolumeName names the volume that a replica of service makes from
// the claimTemplate of a mount, or finds again.
func ClaimTemplateVolumeName(mount, service string, ordinal int) string {
	return fmt.Sprintf("%s-%s-%d", mount, service, ordinal)
}

// MountedVolumes lists the volumes that s mounts: those it claims by name, also
// if it is paused, and those that its replicas have from a claimTemplate.
func (s *Service) MountedVolumes() (claimed, made []OwnerRef) {
	ref := func(namespace, name string) OwnerRef {
		return OwnerRef{ResourceType: ResourceTypeVolume, Namespace: NS(namespace), Name: name}
	}
	for _, m := range s.Volumes {
		switch {
		case m.ClaimTemplate != nil:
			for i := range s.Scale {
				made = append(made, ref(s.Namespace, ClaimTemplateVolumeName(m.Name, s.Name, i)))
			}
		case m.Claim != nil:
			claimed = append(claimed, ref(m.Claim.Volume(s.Namespace)))
		}
	}
	return claimed, made
}

// GetID implements NamespacedResource.
func (v *Volume) GetID() string { return v.ID }

// GetResourceType implements NamespacedResource.
func (v *Volume) GetResourceType() ResourceType { return ResourceTypeVolume }

// String returns the namespaced identifier "<namespace>/<name>".
func (v *Volume) String() string { return v.Namespace + "/" + v.Name }

// ValidateVolumeID checks that id is safe to use as a host path segment:
// 1-253 lowercase letters, digits and hyphens, starting and ending with a
// letter or digit. A UUID passes, as does a claim-template volume name.
func ValidateVolumeID(id string) error {
	if len(id) == 0 || len(id) > 253 {
		return NewValidationError(fmt.Sprintf("volume id %q: must be 1-253 characters", id))
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !alnum && (c != '-' || i == 0 || i == len(id)-1) {
			return NewValidationError(fmt.Sprintf("volume id %q: only lowercase letters, digits and inner hyphens are allowed", id))
		}
	}
	return nil
}

// ValidateVolumePathSegment checks only that id cannot walk out of a
// directory when used as one path segment. It is the floor for volume
// IDs that already exist or are re-created under legacy names;
// ValidateVolumeID is the rule for new client-supplied IDs.
func ValidateVolumePathSegment(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return NewValidationError(fmt.Sprintf("volume id %q: not usable as a path segment", id))
	}
	return nil
}

// MountKey identifies the volume on a node: "<namespace>/<id>", falling
// back to the name when no ID is stamped. The agent keys its mount table
// and mount paths by it, and the orchestrator looks mounts up by it. The
// ID alone is not enough: a claim-template volume's ID is its name, so
// the same service cast into two namespaces yields two volumes with one
// ID.
func (v *Volume) MountKey() string {
	id := v.ID
	if id == "" {
		id = v.Name
	}
	return NS(v.Namespace) + "/" + id
}

// Equals reports whether two Volume resources are functionally equivalent
// for watch purposes.
func (v *Volume) Equals(other Resource) bool {
	o, ok := other.(*Volume)
	if !ok {
		return false
	}
	return v.Name == o.Name &&
		v.Namespace == o.Namespace &&
		v.Status == o.Status &&
		v.BoundNode == o.BoundNode &&
		v.BoundClaim == o.BoundClaim &&
		v.Handle == o.Handle &&
		v.Size == o.Size
}

// VolumeMount declares a volume reference inside a Service or Job container.
// Exactly one of Claim or ClaimTemplate must be set; the other is nil.
type VolumeMount struct {
	// Name is a service-local identifier for the mount.
	Name string `json:"name" yaml:"name"`

	// MountPath is the absolute container path the volume is mounted at.
	MountPath string `json:"mountPath" yaml:"mountPath"`

	// ReadOnly mounts the volume read-only inside the container.
	ReadOnly bool `json:"readOnly,omitempty" yaml:"readOnly,omitempty"`

	// SubPath optionally selects a sub-path within the volume to mount
	// (parity with k8s subPath; useful for sharing one volume across mounts).
	SubPath string `json:"subPath,omitempty" yaml:"subPath,omitempty"`

	// Claim references an existing Volume by name (bare name resolves to the
	// service's namespace; "<ns>/<name>" supports cross-namespace claims).
	Claim *VolumeClaim `json:"claim,omitempty" yaml:"claim,omitempty"`

	// ClaimTemplate provisions per-replica volumes, k8s-StatefulSet style.
	ClaimTemplate *VolumeClaimTemplate `json:"claimTemplate,omitempty" yaml:"claimTemplate,omitempty"`

	// FSUser, if set, owns the mount root after the volume is attached.
	// Pointer so absent/0 are distinguishable. Solves the "fresh ext4
	// is owned by root, container runs as uid 1000, EACCES on first
	// write" pattern without an init step. Applied idempotently once
	// per reconcile — the chown is skipped when the current uid
	// already matches.
	FSUser *int `json:"fsUser,omitempty" yaml:"fsUser,omitempty"`

	// FSGroup, if set, owns the mount root after the volume is
	// attached. Same idempotent semantics as FSUser.
	FSGroup *int `json:"fsGroup,omitempty" yaml:"fsGroup,omitempty"`

	// FSMode, if set, is chmod'd onto the mount root. Octal string
	// ("0775", "0750") so leading zero survives YAML parsing.
	// Idempotent — applied only when current mode differs.
	FSMode string `json:"fsMode,omitempty" yaml:"fsMode,omitempty"`
}

// VolumeInit is one service's unfinished initialization of a volume.
type VolumeInit struct {
	// Dirs are the directories that the service mounts, "." for all of the
	// volume.
	Dirs map[string]DirInit `json:"dirs,omitempty" yaml:"dirs,omitempty"`
}

// DirInit is the state of a directory that was empty when its initialization
// began. Only init steps have written there since.
type DirInit struct {
	// Used means that it wasn't empty, so the steps don't run there.
	Used bool `json:"used,omitempty" yaml:"used,omitempty"`
	// StepsDone identifies the steps that finished.
	StepsDone []string `json:"stepsDone,omitempty" yaml:"stepsDone,omitempty"`
	// Left sums up what the directory held when a step last finished or
	// stopped. It is empty if runed couldn't read the directory.
	Left string `json:"left,omitempty" yaml:"left,omitempty"`
	// Running are the instances whose steps may have written since. Without
	// any, a difference from Left is somebody else's work.
	Running []string `json:"running,omitempty" yaml:"running,omitempty"`
}

// VolumeClaim is a reference to an existing Volume.
type VolumeClaim struct {
	// Name is the bare name (resolved in the service's namespace) or
	// "<namespace>/<name>" for cross-namespace claims.
	Name string `json:"name" yaml:"name"`
}

// Volume names the claimed volume, for a service in namespace ns.
func (c *VolumeClaim) Volume(ns string) (namespace, name string) {
	if before, after, ok := strings.Cut(c.Name, "/"); ok && before != "" {
		return before, after
	}
	return ns, c.Name
}

// VolumeClaimTemplate causes the controller to auto-provision one Volume per
// replica of the owning service. The generated volume name is
// "<mount>-<service>-<ordinal>" with OwnerService set on each.
type VolumeClaimTemplate struct {
	StorageClassName string            `json:"storageClassName,omitempty" yaml:"storageClassName,omitempty"`
	Size             string            `json:"size" yaml:"size"`
	AccessMode       AccessMode        `json:"accessMode" yaml:"accessMode"`
	Parameters       map[string]string `json:"parameters,omitempty" yaml:"parameters,omitempty"`
	ReclaimPolicy    ReclaimPolicy     `json:"reclaimPolicy,omitempty" yaml:"reclaimPolicy,omitempty"`
}

// HostPathWarning returns advice about a volume's parameters if they take the
// hostPath from a secret, and "" otherwise.
func HostPathWarning(params map[string]string) string {
	if ref, err := ParseResourceRef(params["hostPath"]); err != nil || ref.Type != ResourceTypeSecret {
		return ""
	}
	return "hostpath-from-secret: hostPath comes from a secret, but the path isn't kept secret — " +
		"everyone who may read volumes sees it as the volume's handle"
}

// SnapshotSchedule configures recurring driver snapshots for a Volume.
type SnapshotSchedule struct {
	// Cron expression in standard 5-field format ("0 2 * * *").
	Cron string `json:"cron" yaml:"cron"`

	// Retention is the number of historical snapshots to keep. Older
	// snapshots are reaped after each successful new snapshot.
	Retention int `json:"retention,omitempty" yaml:"retention,omitempty"`
}

// validVolumeAccessModes lists the AccessMode constants accepted on
// VolumeClaimTemplate. Drivers further restrict this set via their
// Capabilities; this is just the syntactic check the cast linter applies.
var validVolumeAccessModes = map[AccessMode]bool{
	AccessModeRWO: true,
	AccessModeROX: true,
	AccessModeRWX: true,
}

// validVolumeReclaimPolicies lists the ReclaimPolicy constants accepted on
// VolumeClaimTemplate.
var validVolumeReclaimPolicies = map[ReclaimPolicy]bool{
	ReclaimPolicyRetain: true,
	ReclaimPolicyDelete: true,
}

// ValidateVolumeMounts checks per-mount invariants that can be evaluated
// statically from the spec alone (no store / driver lookups). Used by both
// Service.Validate and ServiceSpec.Validate so the same rules fire from
// the API server's CreateService path and from `rune cast` / `rune lint`.
//
// Rules enforced:
//   - mount.Name and mount.MountPath are required.
//   - MountPath is absolute and not "/".
//   - SubPath, when set, is relative and contains no ".." segments.
//   - Exactly one of Claim / ClaimTemplate is set.
//   - Claim.Name is non-empty.
//   - ClaimTemplate.Size is non-empty and parses with ParseMemory.
//   - ClaimTemplate.AccessMode is required and a known constant.
//   - ClaimTemplate.ReclaimPolicy, if set, is a known constant.
//   - Mount.Name and MountPath are unique within the slice.
func ValidateVolumeMounts(mounts []VolumeMount) error {
	seenNames := make(map[string]bool, len(mounts))
	seenPaths := make(map[string]bool, len(mounts))
	for i, m := range mounts {
		if m.Name == "" {
			return NewValidationError(fmt.Sprintf("volume mount at index %d: name is required", i))
		}
		if seenNames[m.Name] {
			return NewValidationError(fmt.Sprintf("volume mount %q: duplicate name", m.Name))
		}
		// A claim template's name becomes part of a volume ID, and so of a
		// host mount path. Cast enforces a DNS-1123 label; this looser check
		// also runs on stored services, which predate that rule.
		if m.Name == "." || m.Name == ".." || strings.ContainsAny(m.Name, "/\\\x00") {
			return NewValidationError(fmt.Sprintf("volume mount %q: name must not contain path separators", m.Name))
		}
		seenNames[m.Name] = true

		if m.MountPath == "" {
			return NewValidationError(fmt.Sprintf("volume mount %q: mountPath is required", m.Name))
		}
		if !path.IsAbs(m.MountPath) {
			return NewValidationError(fmt.Sprintf("volume mount %q: mountPath %q must be absolute", m.Name, m.MountPath))
		}
		if path.Clean(m.MountPath) == "/" {
			return NewValidationError(fmt.Sprintf("volume mount %q: mountPath cannot be \"/\"", m.Name))
		}
		if seenPaths[m.MountPath] {
			return NewValidationError(fmt.Sprintf("volume mount %q: duplicate mountPath %q", m.Name, m.MountPath))
		}
		seenPaths[m.MountPath] = true

		if m.SubPath != "" {
			if path.IsAbs(m.SubPath) {
				return NewValidationError(fmt.Sprintf("volume mount %q: subPath %q must be relative", m.Name, m.SubPath))
			}
			for _, seg := range strings.Split(m.SubPath, "/") {
				if seg == ".." {
					return NewValidationError(fmt.Sprintf("volume mount %q: subPath %q cannot contain \"..\"", m.Name, m.SubPath))
				}
			}
		}

		switch {
		case m.Claim == nil && m.ClaimTemplate == nil:
			return NewValidationError(fmt.Sprintf("volume mount %q: exactly one of claim or claimTemplate must be set", m.Name))
		case m.Claim != nil && m.ClaimTemplate != nil:
			return NewValidationError(fmt.Sprintf("volume mount %q: claim and claimTemplate are mutually exclusive", m.Name))
		case m.Claim != nil:
			if strings.TrimSpace(m.Claim.Name) == "" {
				return NewValidationError(fmt.Sprintf("volume mount %q: claim.name is required", m.Name))
			}
		case m.ClaimTemplate != nil:
			ct := m.ClaimTemplate
			if strings.TrimSpace(ct.Size) == "" {
				return NewValidationError(fmt.Sprintf("volume mount %q: claimTemplate.size is required", m.Name))
			}
			if _, err := ParseMemory(ct.Size); err != nil {
				return NewValidationError(fmt.Sprintf("volume mount %q: invalid claimTemplate.size %q: %v", m.Name, ct.Size, err))
			}
			if ct.AccessMode == "" {
				return NewValidationError(fmt.Sprintf("volume mount %q: claimTemplate.accessMode is required", m.Name))
			}
			if !validVolumeAccessModes[ct.AccessMode] {
				return NewValidationError(fmt.Sprintf("volume mount %q: invalid claimTemplate.accessMode %q (allowed: ReadWriteOnce, ReadOnlyMany, ReadWriteMany)", m.Name, ct.AccessMode))
			}
			if ct.ReclaimPolicy != "" && !validVolumeReclaimPolicies[ct.ReclaimPolicy] {
				return NewValidationError(fmt.Sprintf("volume mount %q: invalid claimTemplate.reclaimPolicy %q (allowed: retain, delete)", m.Name, ct.ReclaimPolicy))
			}
		}
	}
	return nil
}

// systemMountBlocklist is the set of host paths that may never be used as a
// container mount-point. Mounting these confuses the runtime and is a
// common foot-gun (writing to /proc breaks PID semantics, mounting over
// /dev hides device nodes, exposing docker.sock is a sandbox escape).
var systemMountBlocklist = map[string]bool{
	"/proc":                           true,
	"/sys":                            true,
	"/dev":                            true,
	"/var/run/docker.sock":            true,
	"/run/docker.sock":                true,
	"/var/run/containerd.sock":        true,
	"/run/containerd/containerd.sock": true,
}

// ValidateMountPathConflicts enforces cast-time invariants that span multiple
// mount kinds on a single Service spec. All checks are statically evaluable
// — no store or driver lookups required.
//
// Rules enforced:
//   - No two mounts (volume + secret + configmap) may share a mountPath.
//   - No mountPath may sit inside (or equal) any path in
//     systemMountBlocklist (/proc, /sys, /dev, container-runtime sockets).
//   - When a service is RWO-attached and Scale > 1, the controller cannot
//     bind the same volume to N replicas; flag the spec at cast-time.
//
// The owner argument is a free-form label ("service foo", "job bar")
// included in error messages.
func ValidateMountPathConflicts(owner string, scale int, vols []VolumeMount, secs []SecretMount, cfgs []ConfigmapMount) error {
	type pathSrc struct {
		kind string
		name string
	}
	seen := make(map[string]pathSrc)
	check := func(kind, name, mp string) error {
		if mp == "" {
			return nil
		}
		clean := path.Clean(mp)
		// system-path blocklist (exact OR prefix).
		for blocked := range systemMountBlocklist {
			if clean == blocked || strings.HasPrefix(clean, blocked+"/") {
				return NewValidationError(fmt.Sprintf("%s: %s mount %q: mountPath %q is on the system blocklist (%s)", owner, kind, name, mp, blocked))
			}
		}
		if prev, ok := seen[clean]; ok {
			return NewValidationError(fmt.Sprintf("%s: %s mount %q: mountPath %q already used by %s mount %q", owner, kind, name, mp, prev.kind, prev.name))
		}
		seen[clean] = pathSrc{kind: kind, name: name}
		return nil
	}
	for _, m := range vols {
		if err := check("volume", m.Name, m.MountPath); err != nil {
			return err
		}
	}
	for _, m := range secs {
		if err := check("secret", m.Name, m.MountPath); err != nil {
			return err
		}
	}
	for _, m := range cfgs {
		if err := check("configmap", m.Name, m.MountPath); err != nil {
			return err
		}
	}
	return ValidateClaimScale(owner, scale, vols)
}

// ValidateClaimScale refuses a `claim:` mount (one existing volume) at
// scale > 1: replicas past the first could never bind it. claimTemplate is
// fine, since each replica gets its own volume.
func ValidateClaimScale(owner string, scale int, vols []VolumeMount) error {
	if scale <= 1 {
		return nil
	}
	for _, m := range vols {
		if m.Claim != nil {
			return NewValidationError(fmt.Sprintf("%s: volume mount %q: claim references a single volume but scale=%d (use claimTemplate for per-replica volumes)", owner, m.Name, scale))
		}
	}
	return nil
}

// processRuntimeAllowedStorageClasses lists the StorageClass names a
// process-runtime service is permitted to bind to via claimTemplate.
// Process services run as host processes (no container mount namespace),
// so anything that needs a real driver mount (NFS, S3 FUSE, block
// devices, etc.) is meaningless or unsafe; only the local host-path
// drivers make sense.
var processRuntimeAllowedStorageClasses = map[string]struct{}{
	"":           {}, // empty == cluster default; resolved server-side. Allowed.
	"local":      {},
	"local-host": {},
}

// ValidateProcessRuntimeVolumes flags claimTemplate mounts on process-runtime
// services that target a StorageClass other than the local host-path
// classes. This is a static cast-time check intended to catch obvious
// misuse early — it does NOT cover Claim references to pre-existing
// volumes (those require a store lookup and are validated at bind time).
//
// The owner argument is a free-form label included in error messages.
func ValidateProcessRuntimeVolumes(owner string, runtime RuntimeType, vols []VolumeMount) error {
	if runtime != RuntimeTypeProcess {
		return nil
	}
	for _, m := range vols {
		if m.ClaimTemplate == nil {
			continue
		}
		sc := m.ClaimTemplate.StorageClassName
		if _, ok := processRuntimeAllowedStorageClasses[sc]; ok {
			continue
		}
		return NewValidationError(fmt.Sprintf(
			"%s: volume mount %q: storageClassName %q is not supported for runtime=process (use one of: local, local-host, or omit for cluster default)",
			owner, m.Name, sc))
	}
	return nil
}

// The Volume fields below are the control plane's and the storage driver's;
// a client that sets them on a write is ignored. Why each is server-owned:
//
//   - Handle + Status are the load-bearing pair: a client-chosen Handle on a
//     volume written already Available skips provisioning and is bind-mounted
//     verbatim.
//   - ID is adopted by id-tagging drivers — awsebs Provision reuses any EBS
//     volume tagged rune.io/volume-id == Volume.ID (pkg/storage/driver/awsebs),
//     so a client-chosen ID could take over another tenant's disk. (The mount
//     key is namespace-prefixed, ns/id, so the mount path itself does not
//     collide cross-namespace.) Zeroing ID lets the repo mint a uuid.
//   - OwnedBy is the release-ownership stamp; a direct client write must not
//     claim release ownership. The release applier re-stamps it after these
//     helpers run.
//   - Kept protects the volume's data, so only the commands for it end it.
//   - The binding and driver-output fields travel with them.
//
// Timestamps are handled by the repo (CreatedAt stamped unconditionally on
// create), not here.

// ZeroServerOwnedVolumeFields clears the control-plane fields on a volume a
// client is creating, so provisioning assigns them. A zero Status reconciles
// as Pending.
func ZeroServerOwnedVolumeFields(v *Volume) {
	if v == nil {
		return
	}
	v.ID = ""
	v.Handle = ""
	v.DriverParameters = nil
	v.OwnerService = ""
	v.BoundNode = ""
	v.BoundClaim = ""
	v.Status = ""
	v.StatusReason = ""
	v.Message = ""
	v.InitializedFor = nil
	v.Initializing = nil
	v.InitReported = nil
	v.Kept = nil
	v.OwnedBy = nil
}

// CarryServerOwnedVolumeFields copies the control-plane fields from the
// stored volume onto an incoming update, so a client update cannot rewrite
// them (e.g. flip a provisioning volume to Available with a chosen Handle).
// The release applier overwrites OwnedBy with the current stamp after calling
// this.
func CarryServerOwnedVolumeFields(stored, v *Volume) {
	if stored == nil || v == nil {
		return
	}
	v.ID = stored.ID
	v.Handle = stored.Handle
	v.DriverParameters = stored.DriverParameters
	v.OwnerService = stored.OwnerService
	v.BoundNode = stored.BoundNode
	v.BoundClaim = stored.BoundClaim
	v.Status = stored.Status
	v.StatusReason = stored.StatusReason
	v.Message = stored.Message
	v.InitializedFor = stored.InitializedFor
	v.Initializing = stored.Initializing
	v.InitReported = stored.InitReported
	v.OwnedBy = stored.OwnedBy
	CarryVolumeKept(stored, v)
}

// CarryVolumeKept copies the mark from the stored volume onto an incoming
// update. The update's reclaim policy then applies once the mark is gone.
func CarryVolumeKept(stored, v *Volume) {
	policy := v.ReclaimPolicy
	if v.Kept != nil && policy == ReclaimPolicyRetain { // v was read while kept
		policy = v.Kept.ReclaimPolicy
	}
	v.Kept, v.ReclaimPolicy = nil, policy
	if stored.Kept != nil {
		v.Kept = &VolumeKept{Since: stored.Kept.Since, ReclaimPolicy: policy, Leftover: stored.Kept.Leftover, Needed: stored.Kept.Needed, Found: stored.Kept.Found}
		v.ReclaimPolicy = ReclaimPolicyRetain
	}
}

// ErrStorageClassImmutable is what a write gets for changing the storage class
// of a volume whose provisioning has started. Its storage belongs to that
// class's driver, so delete, reclaim and mount must keep reaching it.
// VolumeReasonStorageClassChanged marks a volume whose class changed while it
// provisioned; it is recorded under the class whose driver made its storage.
const VolumeReasonStorageClassChanged = "StorageClassChanged"

// VolumeReasonTargetHasData marks a volume that wasn't restored from its
// snapshot because its storage already has data.
const VolumeReasonTargetHasData = "TargetHasData"

// VolumeReasonRestoreInterrupted marks a volume whose restore from a snapshot
// was cut off, and might leave a second disk behind if it were repeated.
const VolumeReasonRestoreInterrupted = "RestoreInterrupted"

// VolumeReasonProvisionFailedWillRetry marks a volume whose provision failed
// with a retry scheduled: its class is about to be provisioned again.
const VolumeReasonProvisionFailedWillRetry = "ProvisionFailedWillRetry"

var ErrStorageClassImmutable = errors.New("storage class cannot change once a volume is provisioned")

// StorageClassChangeError names the volume and both classes. It matches
// ErrStorageClassImmutable with errors.Is.
type StorageClassChangeError struct {
	Namespace, Name   string
	Stored, Requested string
}

func (e *StorageClassChangeError) Error() string {
	return fmt.Sprintf("volume %s/%s has storage class %q; requested %q: a volume's class cannot change once it is provisioned; create a new volume",
		e.Namespace, e.Name, e.Stored, e.Requested)
}

func (e *StorageClassChangeError) Is(target error) bool { return target == ErrStorageClassImmutable }

// CheckStorageClassChange refuses a write that would change a volume's class
// once provisioning has started: once it is Provisioning, has storage, or has
// a provision retry scheduled (the retry, run on the volume controller's
// watch loop, provisions the stored class without writing Provisioning
// first). An unchanged or empty incoming class is not a change, so
// re-applying the same spec, or a write that leaves the class out, always
// passes. A volume that failed for good before any storage was made stays
// editable, so a wrong class can still be fixed. defaultClass names the
// cluster default: a volume provisioned before its class was recorded has an
// empty one, and setting it to the default only records what made it.
func CheckStorageClassChange(stored, incoming *Volume, defaultClass string) error {
	if stored == nil || incoming == nil || incoming.StorageClassName == "" ||
		incoming.StorageClassName == stored.StorageClassName {
		return nil
	}
	if stored.StorageClassName == "" && defaultClass != "" && incoming.StorageClassName == defaultClass {
		return nil
	}
	retrying := stored.Status == VolumeStatusFailed && stored.StatusReason == VolumeReasonProvisionFailedWillRetry
	if stored.Handle == "" && stored.Status != VolumeStatusProvisioning && !retrying {
		return nil
	}
	return &StorageClassChangeError{Namespace: stored.Namespace, Name: stored.Name,
		Stored: stored.StorageClassName, Requested: incoming.StorageClassName}
}

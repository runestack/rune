// Volume mount resolution: readiness waits, mount-target lookup, claim
// templates. Split from instance_controller.go (RUNE-311).

package instance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
)

// mountBinder owns secret/config/volume mount resolution. resolver and
// nodeID are read through the controller at each use, never captured: the
// orchestrator gets both when it starts, after the controller is built.
type mountBinder struct {
	store      store.Store
	secretRepo *repos.SecretRepo
	configRepo *repos.ConfigmapRepo
	resolver   func() MountResolver
	nodeID     func() string
}

func newMountBinder(st store.Store, secretRepo *repos.SecretRepo, configRepo *repos.ConfigmapRepo, resolver func() MountResolver, nodeID func() string) *mountBinder {
	return &mountBinder{store: st, secretRepo: secretRepo, configRepo: configRepo, resolver: resolver, nodeID: nodeID}
}

// Thin delegators: lifecycle code and existing tests call these on the
// controller; the logic lives on mountBinder.
func (c *Controller) resolveMounts(ctx context.Context, service *types.Service, instance *types.Instance) error {
	return c.mounts.resolveMounts(ctx, service, instance)
}

func (c *Controller) resolveVolumeMount(ctx context.Context, service *types.Service, instance *types.Instance, m types.VolumeMount) (types.ResolvedVolumeMount, error) {
	return c.mounts.resolveVolumeMount(ctx, service, instance, m)
}

// resolveMounts resolves secret and config mounts for an instance by fetching the actual data
func (b *mountBinder) resolveMounts(ctx context.Context, service *types.Service, instance *types.Instance) error {
	// Initialize metadata if not present
	if instance.Metadata == nil {
		instance.Metadata = &types.InstanceMetadata{}
	}

	// A retry can follow a spec that dropped some of these.
	instance.Metadata.SecretMounts = nil
	instance.Metadata.ConfigmapMounts = nil
	instance.Metadata.VolumeMounts = nil

	// Resolve secret mounts
	if len(service.SecretMounts) > 0 {
		instance.Metadata.SecretMounts = make([]types.ResolvedSecretMount, 0, len(service.SecretMounts))

		for _, mount := range service.SecretMounts {
			// Determine secret name; default to mount.Name if SecretName is omitted
			secretName := mount.SecretName
			if secretName == "" {
				secretName = mount.Name
			}
			// Get the secret from the store
			secret, err := b.secretRepo.Get(ctx, service.Namespace, secretName)
			if err != nil {
				return fmt.Errorf("failed to get secret %s for mount %s: %w", secretName, mount.Name, err)
			}

			// Create resolved mount
			resolvedMount := types.ResolvedSecretMount{
				Name:      mount.Name,
				MountPath: mount.MountPath,
				Data:      secret.Data,
				Items:     mount.Items,
			}

			instance.Metadata.SecretMounts = append(instance.Metadata.SecretMounts, resolvedMount)
		}
	}

	// Resolve config mounts
	if len(service.ConfigmapMounts) > 0 {
		instance.Metadata.ConfigmapMounts = make([]types.ResolvedConfigmapMount, 0, len(service.ConfigmapMounts))

		for _, mount := range service.ConfigmapMounts {
			// Determine config name; default to mount.Name if ConfigName is omitted
			configName := mount.ConfigmapName
			if configName == "" {
				configName = mount.Name
			}
			// Get the config from the store
			config, err := b.configRepo.Get(ctx, service.Namespace, configName)
			if err != nil {
				return fmt.Errorf("failed to get config %s for mount %s: %w", configName, mount.Name, err)
			}

			// Create resolved mount
			resolvedMount := types.ResolvedConfigmapMount{
				Name:      mount.Name,
				MountPath: mount.MountPath,
				Data:      config.Data,
				Items:     mount.Items,
			}

			instance.Metadata.ConfigmapMounts = append(instance.Metadata.ConfigmapMounts, resolvedMount)
		}
	}

	// Resolve volume mounts.
	//
	// - Claim: looks up an existing Volume by name (cross-namespace via
	//   "ns/name"); fails if not yet Available.
	// - ClaimTemplate: idempotently creates a per-instance Volume named
	//   "<mount.Name>-<service.Name>-<ordinal>" with OwnerService set,
	//   then waits for the VolumeController to provision it.
	//
	// Mounts that resolve to a not-yet-Available volume surface as a
	// reconcile error so the instance status reports the cause; the
	// service reconciler retries on the next tick.
	if len(service.Volumes) > 0 {
		if err := b.recordIntendedMounts(ctx, service, instance); err != nil {
			return err
		}
		instance.Metadata.VolumeMounts = make([]types.ResolvedVolumeMount, 0, len(service.Volumes))
		for _, m := range service.Volumes {
			resolved, err := b.resolveVolumeMount(ctx, service, instance, m)
			if err != nil {
				return fmt.Errorf("failed to resolve volume mount %q: %w", m.Name, err)
			}
			instance.Metadata.VolumeMounts = append(instance.Metadata.VolumeMounts, resolved)
		}
	}

	return nil
}

// volumeReadyPollInterval / volumeReadyTimeout bound waitForVolumeReady.
// The timeout is deliberately modest: the reconcile loop is serial, so a
// long block here stalls every other service. Provisioning a volume to
// Available (a DO createVolume call + the VolumeController marking it)
// normally completes in seconds; a volume that needs longer falls back
// to the instance-create retry (recordCreateFailure / NextCreateAttemptAt).
const (
	volumeReadyPollInterval = 2 * time.Second
	volumeReadyTimeout      = 60 * time.Second
)

// mountTargetPollInterval / mountTargetTimeout bound waitForMountTarget.
// After stamping BoundNode the agent volumes Subsystem still needs a
// watch/reconcile tick to Attach+Mount and record the target; without
// this wait a fresh cast always races into LaunchFailed/VolumeNotReady.
//
// Vars rather than consts purely so tests can shorten the wait; nothing in
// production reassigns them.
var (
	mountTargetPollInterval = 500 * time.Millisecond
	mountTargetTimeout      = 45 * time.Second
)

// waitForVolumeReady polls the volume row until it is Available/Bound,
// reaches a terminal-failure status, or the timeout / ctx fires. It
// exists so an instance create racing ahead of asynchronous volume
// provisioning waits briefly rather than failing on a still-Pending
// volume.
func (b *mountBinder) waitForVolumeReady(ctx context.Context, ns, name string) (types.Volume, error) {
	deadline := time.Now().Add(volumeReadyTimeout)
	for {
		var vol types.Volume
		if err := b.store.Get(ctx, types.ResourceTypeVolume, ns, name, &vol); err != nil {
			return types.Volume{}, fmt.Errorf("get volume %s/%s: %w", ns, name, err)
		}
		switch vol.Status {
		case types.VolumeStatusAvailable, types.VolumeStatusBound:
			return vol, nil
		case types.VolumeStatusStalled, types.VolumeStatusFailed, types.VolumeStatusReleased:
			// Terminal — provisioning will not recover on its own.
			return types.Volume{}, fmt.Errorf("volume %s/%s is not ready (status=%s, reason=%q)", ns, name, vol.Status, vol.StatusReason)
		}
		// Pending / Provisioning / "" — still coming up.
		if time.Now().After(deadline) {
			return types.Volume{}, fmt.Errorf("volume %s/%s is not ready (status=%s, reason=%q): not Available after %s", ns, name, vol.Status, vol.StatusReason, volumeReadyTimeout)
		}
		select {
		case <-ctx.Done():
			return types.Volume{}, ctx.Err()
		case <-time.After(volumeReadyPollInterval):
		}
	}
}

// waitForMountTarget polls the agent MountResolver until the volume is
// mounted on this node or the timeout fires.
func (b *mountBinder) waitForMountTarget(ctx context.Context, vol types.Volume, ns, name string) (string, error) {
	key := vol.MountKey()
	deadline := time.Now().Add(mountTargetTimeout)
	for {
		if target, ok := b.resolver().MountTargetFor(key); ok && target != "" {
			return target, nil
		}
		if time.Now().After(deadline) {
			// Include the agent's last bring-up failure when it can report
			// one. "not yet mounted (will retry)" on its own is actively
			// misleading for a non-transient cause like a rejected cloud
			// credential: it implies waiting will fix it, and hides the only
			// detail an operator can act on.
			if reporter, ok := b.resolver().(MountErrorReporter); ok {
				if cause, has := reporter.MountErrorFor(key); has && cause != "" {
					return "", fmt.Errorf("volume %s/%s not yet mounted on node %s: %s", ns, name, b.nodeID(), cause)
				}
			}
			return "", fmt.Errorf("volume %s/%s not yet mounted on node %s (will retry)", ns, name, b.nodeID())
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(mountTargetPollInterval):
		}
	}
}

// resolveVolumeMount converts a Service.VolumeMount into the runner-facing
// ResolvedVolumeMount by looking up (or auto-provisioning, for the
// ClaimTemplate form) the bound Volume and using its Handle as the
// host-side bind source.
func (b *mountBinder) resolveVolumeMount(ctx context.Context, service *types.Service, instance *types.Instance, m types.VolumeMount) (types.ResolvedVolumeMount, error) {
	switch {
	case m.Claim != nil && m.ClaimTemplate != nil:
		return types.ResolvedVolumeMount{}, fmt.Errorf("volume mount %q sets both claim and claimTemplate; pick one", m.Name)
	case m.Claim == nil && m.ClaimTemplate == nil:
		return types.ResolvedVolumeMount{}, fmt.Errorf("volume mount %q sets neither claim nor claimTemplate", m.Name)
	}

	// Resolve the Volume reference: ClaimTemplate drives idempotent
	// auto-creation, Claim is a straight lookup.
	ns, name := mountedVolumeRef(service, instance, m)
	if m.ClaimTemplate != nil {
		if err := b.ensureClaimTemplateVolume(ctx, service, m, name, instance.Ordinal); err != nil {
			return types.ResolvedVolumeMount{}, fmt.Errorf("ensure claim-template volume %s/%s: %w", ns, name, err)
		}
	}

	// A claim-template volume is provisioned asynchronously by the
	// VolumeController. Briefly wait for it rather than failing the
	// instance create the instant it is still Pending — otherwise a
	// fresh `rune cast` of a stateful service always reports
	// LaunchFailed before provisioning has had a chance to finish.
	vol, err := b.waitForVolumeReady(ctx, ns, name)
	if err != nil {
		return types.ResolvedVolumeMount{}, err
	}

	// Bind the volume to this node + consuming instance so the agent-
	// side volumes Subsystem will Attach + Mount it. The Subsystem
	// gates on BoundNode == nodeID (see internal/agent/volumes/
	// subsystem.go shouldMount). BoundClaim records which instance
	// currently owns the binding.
	if nodeID := b.nodeID(); nodeID != "" {
		bound, err := b.bindVolume(ctx, vol, service.Namespace+"/"+instance.Name, instance, nodeID, m.ReadOnly)
		if err != nil {
			return types.ResolvedVolumeMount{}, err
		}
		vol = bound
	}

	// Resolve the bind source. When a MountResolver is wired (production
	// runed), the agent-side Subsystem owns the host-path mapping; we
	// require it to have reported a target before launching, because for
	// any driver where Handle is not a host path (do-volume, future cloud
	// drivers) a bare Handle is not a valid Docker bind source. The error
	// is transient — the service reconciler retries until the Subsystem
	// has finished Attach + Mount.
	//
	// When no MountResolver is wired (dev/standalone, tests), fall back
	// to Volume.Handle. That's the historical behaviour and is correct
	// for the in-tree local / local-host drivers where Handle == host
	// path.
	var source string
	if b.resolver() != nil {
		target, err := b.waitForMountTarget(ctx, vol, ns, name)
		if err != nil {
			return types.ResolvedVolumeMount{}, err
		}
		source = target
	} else {
		source = vol.Handle
	}
	if source == "" {
		return types.ResolvedVolumeMount{}, fmt.Errorf("volume %s/%s has no mount source", ns, name)
	}

	return types.ResolvedVolumeMount{
		Name:            m.Name,
		MountPath:       m.MountPath,
		Source:          source,
		VolumeName:      name,
		VolumeNamespace: ns,
		ReadOnly:        m.ReadOnly,
		SubPath:         m.SubPath,
	}, nil
}

// applyVolumeOwnership applies fsUser / fsGroup / fsMode to the mount roots,
// idempotently. Solves the "fresh ext4 owned by root, container runs as uid N,
// EACCES on first write" pattern without an init-step chown. Only
// runs when the operator opted in — absent fields are a no-op so
// local-host mounts (operator-managed paths) aren't stomped on.
func applyVolumeOwnership(service *types.Service, instance *types.Instance) error {
	if instance.Metadata == nil {
		return nil
	}
	for _, m := range service.Volumes {
		for _, rm := range instance.Metadata.VolumeMounts {
			if rm.Name != m.Name {
				continue
			}
			if err := applyFSOwnership(rm.Source, m.FSUser, m.FSGroup, m.FSMode); err != nil {
				return fmt.Errorf("failed to resolve volume mount %q: apply fs ownership on %s (volume %s/%s): %w", m.Name, rm.Source, rm.VolumeNamespace, rm.VolumeName, err)
			}
		}
	}
	return nil
}

// volumesMounted reports whether a replacement for the instance would get
// the volumes it uses without waiting: each is in a state that can be
// mounted, and mounted on this node right now.
func (b *mountBinder) volumesMounted(ctx context.Context, service *types.Service, instance *types.Instance) bool {
	if len(service.Volumes) == 0 {
		return true
	}
	if instance.Metadata == nil || len(instance.Metadata.VolumeMounts) != len(service.Volumes) {
		return false
	}
	resolver := b.resolver()
	for _, m := range instance.Metadata.VolumeMounts {
		var vol types.Volume
		if err := b.store.Get(ctx, types.ResourceTypeVolume, m.VolumeNamespace, m.VolumeName, &vol); err != nil {
			return false
		}
		if vol.Status != types.VolumeStatusAvailable && vol.Status != types.VolumeStatusBound {
			return false
		}
		if resolver == nil {
			continue // volume handles are used as paths
		}
		if target, ok := resolver.MountTargetFor(vol.MountKey()); !ok || target == "" {
			return false
		}
	}
	return true
}

// mountedVolumeRef names the volume a service mount resolves to. A
// claim-template volume binds to the instance's ordinal slot, carried on
// the instance rather than parsed from its name.
func mountedVolumeRef(service *types.Service, instance *types.Instance, m types.VolumeMount) (ns, name string) {
	ns = service.Namespace
	if m.ClaimTemplate != nil {
		return ns, types.ClaimTemplateVolumeName(m.Name, service.Name, instance.Ordinal)
	}
	return m.Claim.Volume(ns)
}

// recordIntendedMounts stores, before any of them is bound, the volumes
// the instance is about to mount, so it counts as their user
// (types.VolumeUsers) from the moment it may bind or share one. Otherwise
// a reader that shares a volume without taking its claim is invisible
// until its Starting write, and a delete or detach in between unmounts the
// volume under it. All are written at once: a partial list would read as
// "recorded without" the rest. A recorded mount that is unchanged keeps
// its resolved source.
func (b *mountBinder) recordIntendedMounts(ctx context.Context, service *types.Service, instance *types.Instance) error {
	intended := make([]types.ResolvedVolumeMount, 0, len(service.Volumes))
	for _, m := range service.Volumes {
		if (m.Claim == nil) == (m.ClaimTemplate == nil) {
			continue // resolveVolumeMount reports it
		}
		ns, name := mountedVolumeRef(service, instance, m)
		intended = append(intended, types.ResolvedVolumeMount{
			Name: m.Name, MountPath: m.MountPath, VolumeName: name, VolumeNamespace: ns,
			ReadOnly: m.ReadOnly, SubPath: m.SubPath,
		})
	}
	var stored types.Instance
	err := b.store.UpdateFunc(ctx, types.ResourceTypeInstance, instance.Namespace, instance.ID, &stored, func() error {
		if stored.Metadata == nil {
			stored.Metadata = &types.InstanceMetadata{}
		}
		next := make([]types.ResolvedVolumeMount, len(intended))
		copy(next, intended)
		for i := range next {
			for _, old := range stored.Metadata.VolumeMounts {
				if old.Name == next[i].Name && old.VolumeName == next[i].VolumeName &&
					old.VolumeNamespace == next[i].VolumeNamespace && old.ReadOnly == next[i].ReadOnly {
					next[i].Source = old.Source
				}
			}
		}
		if reflect.DeepEqual(next, stored.Metadata.VolumeMounts) {
			return store.ErrSkipUpdate
		}
		stored.Metadata.VolumeMounts = next
		return nil
	})
	if err != nil {
		return fmt.Errorf("record the volumes instance %s will mount (will retry): %w", instance.Name, err)
	}
	return nil
}

// ensureClaimTemplateVolume creates the per-replica Volume row from a
// ClaimTemplate the first time it is observed. It is idempotent: a
// pre-existing volume with the same namespace+name is left alone (the
// VolumeController owns subsequent mutations).
func (b *mountBinder) ensureClaimTemplateVolume(ctx context.Context, service *types.Service, m types.VolumeMount, name string, ordinal int) error {
	ns := service.Namespace
	var existing types.Volume
	if err := b.store.Get(ctx, types.ResourceTypeVolume, ns, name, &existing); err == nil {
		return nil
	}
	// The name is also the new volume's ID, which becomes a host mount
	// path segment. Checked only here, at creation: existing volumes keep
	// mounting, and a legacy name such as "data_dir-api-0" can still be
	// re-created; only path-unsafe names are refused.
	if err := types.ValidateVolumePathSegment(name); err != nil {
		return fmt.Errorf("claim template %q: %w", m.Name, err)
	}

	tpl := m.ClaimTemplate
	now := time.Now().UTC()
	vol := &types.Volume{
		ID:               name,
		Name:             name,
		Namespace:        ns,
		StorageClassName: tpl.StorageClassName,
		Size:             tpl.Size,
		AccessMode:       tpl.AccessMode,
		Parameters:       tpl.Parameters,
		ReclaimPolicy:    tpl.ReclaimPolicy,
		OwnerService:     fmt.Sprintf("%s/%s", ns, service.Name),
		BoundClaim:       fmt.Sprintf("%s/%s/%d", service.Name, m.Name, ordinal),
		Status:           types.VolumeStatusPending,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := b.store.Create(ctx, types.ResourceTypeVolume, ns, name, vol); err != nil {
		// A racing reconcile may have created it; tolerate that.
		var exists types.Volume
		if getErr := b.store.Get(ctx, types.ResourceTypeVolume, ns, name, &exists); getErr == nil {
			return nil
		}
		return err
	}
	return nil
}

// errClaimMoved aborts a bind whose claim changed after its holder was
// checked, so the check runs again against the new claim.
var errClaimMoved = errors.New("volume claim changed during bind")

// bindAttempts bounds how often a bind re-checks a claim that keeps moving.
const bindAttempts = 3

// releaseDroppedClaims lets go of the volumes that an earlier attempt of the
// instance claimed and that its spec no longer mounts. Its record says
// nothing about them any more, so the claim alone would keep them in use.
// One that another instance uses stays bound. Only a retry has had an
// earlier attempt.
func (c *Controller) releaseDroppedClaims(ctx context.Context, instance *types.Instance, retry bool) {
	if !retry {
		return
	}
	var volumes []types.Volume
	if err := c.store.ListAll(ctx, types.ResourceTypeVolume, &volumes); err != nil {
		c.logger.Warn("Failed to look up volumes an earlier attempt claimed",
			log.Str("instance", instance.ID), log.Err(err))
		return
	}
	claim := types.NS(instance.Namespace) + "/" + instance.Name
	var instances []types.Instance
	for _, vol := range volumes {
		ns, name, _ := strings.Cut(vol.BoundClaim, "/")
		if _, mounts := types.VolumeMountOf(*instance, vol); mounts || types.NS(ns)+"/"+name != claim {
			continue
		}
		if instances == nil {
			if err := c.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
				return
			}
		}
		if len(types.VolumeUsers(vol, instances, instance.ID)) == 0 {
			c.releaseVolume(ctx, vol)
		}
	}
}

// releaseVolume clears vol's binding, unless it was written since: a bind
// that shares the volume rewrites the same binding, for a user the caller
// didn't see.
func (c *Controller) releaseVolume(ctx context.Context, vol types.Volume) {
	var stored types.Volume
	err := c.store.UpdateFunc(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &stored, func() error {
		if stored.BoundNode != vol.BoundNode || stored.BoundClaim != vol.BoundClaim ||
			!stored.UpdatedAt.Equal(vol.UpdatedAt) {
			return store.ErrSkipUpdate
		}
		stored.BoundNode, stored.BoundClaim = "", ""
		if stored.Handle != "" && stored.Status == types.VolumeStatusBound {
			stored.Status = types.VolumeStatusAvailable
		}
		stored.UpdatedAt = time.Now().UTC()
		return nil
	})
	if err != nil {
		c.logger.Warn("Failed to release a volume the spec no longer mounts",
			log.Str("volume", vol.Name), log.Err(err))
	}
}

// bindVolume points vol's binding at this node and instance, unless an
// instance that may still be running uses it. Taking the binding moves
// BoundNode, and the agent on the old node then unmounts the volume under
// whatever is running there.
func (b *mountBinder) bindVolume(ctx context.Context, vol types.Volume, newClaim string, instance *types.Instance, nodeID string, readOnly bool) (types.Volume, error) {
	for attempt := 0; attempt < bindAttempts; attempt++ {
		if vol.Status != types.VolumeStatusAvailable && vol.Status != types.VolumeStatusBound {
			return vol, fmt.Errorf("volume %s/%s is not ready (status=%s, reason=%q)", vol.Namespace, vol.Name, vol.Status, vol.StatusReason)
		}
		// Users are read outside the write transaction: the lock-based
		// stores deadlock on a read inside UpdateFunc. The write then
		// re-checks that the binding is still the one checked here.
		shared, err := b.checkVolumeUsers(ctx, vol, instance, nodeID, readOnly)
		if err != nil {
			return vol, err
		}
		node, claim := nodeID, newClaim
		if shared {
			node, claim = vol.BoundNode, vol.BoundClaim
		}
		// Written even when the binding stays as it is: the write is what a
		// delete racing this bind sees, and it refuses a volume being deleted.
		bound, err := b.writeBinding(ctx, vol, node, claim)
		if errors.Is(err, errClaimMoved) {
			var fresh types.Volume
			if err := b.store.Get(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &fresh); err != nil {
				return vol, fmt.Errorf("bind volume %s/%s: re-read: %w", vol.Namespace, vol.Name, err)
			}
			vol = fresh
			continue
		}
		return bound, err
	}
	return vol, fmt.Errorf("bind volume %s/%s: its claim kept changing (will retry)", vol.Namespace, vol.Name)
}

// writeBinding points vol's binding at nodeID and newClaim, on the record
// as stored: writing the copy read earlier whole would undo anything
// written since, such as a release adopting the volume. It returns
// errClaimMoved if the binding is no longer the one in vol.
func (b *mountBinder) writeBinding(ctx context.Context, vol types.Volume, nodeID, newClaim string) (types.Volume, error) {
	var stored types.Volume
	wrote := false
	err := b.store.UpdateFunc(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &stored, func() error {
		wrote = false // UpdateFunc re-runs this on a conflict
		if stored.BoundNode != vol.BoundNode || stored.BoundClaim != vol.BoundClaim {
			return errClaimMoved
		}
		// A delete marks the volume Released once it has found no users.
		if stored.Status != types.VolumeStatusAvailable && stored.Status != types.VolumeStatusBound {
			return fmt.Errorf("volume %s/%s is not ready (status=%s, reason=%q)", stored.Namespace, stored.Name, stored.Status, stored.StatusReason)
		}
		stored.BoundNode = nodeID
		stored.BoundClaim = newClaim
		stored.UpdatedAt = time.Now().UTC()
		wrote = true
		return nil
	})
	if errors.Is(err, errClaimMoved) {
		return vol, err
	}
	if err != nil {
		return vol, fmt.Errorf("bind volume %s/%s to node %s: %w", vol.Namespace, vol.Name, nodeID, err)
	}
	if wrote {
		return stored, nil
	}
	return vol, nil
}

// checkVolumeUsers refuses the bind while an instance that may be running
// uses vol where it is mounted (see types.VolumeUsers): taking the binding
// from another node unmounts it under them, and on this node two writers of
// a ReadWriteOnce volume are refused. A user recorded on another node lost
// the volume when the binding left it; that is how `rune volume detach
// --force` frees a volume held on a lost node.
//
// shared reports that the volume is bound here and this mount may share it
// without the claim: read-only, or a volume many may use. A writer of a
// ReadWriteOnce volume always takes the claim, so two such writers racing
// meet in the compare-and-set write. A lookup error refuses: guessing wrong
// here is a disk pulled from under a running container.
func (b *mountBinder) checkVolumeUsers(ctx context.Context, vol types.Volume, instance *types.Instance, nodeID string, readOnly bool) (shared bool, err error) {
	if vol.BoundNode == "" {
		return false, nil
	}
	var instances []types.Instance
	if err := b.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
		return false, fmt.Errorf("volume %s/%s: check which instances use it (will retry): %w", vol.Namespace, vol.Name, err)
	}
	users := types.VolumeUsers(vol, instances, instance.ID)
	blocking := users
	if vol.BoundNode == nodeID {
		blocking = make([]types.Instance, 0, len(users))
		for _, u := range users {
			if !stillBinding(u, vol) {
				blocking = append(blocking, u)
			}
		}
	}
	if holder := types.VolumeHolder(vol, blocking, nodeID, readOnly); holder != nil {
		return false, types.VolumeInUseError(vol, *holder, nodeID)
	}
	// A writer of a ReadWriteOnce volume takes the claim even when no one
	// else writes; everyone else shares.
	rwo := vol.AccessMode != types.AccessModeRWX && vol.AccessMode != types.AccessModeROX
	return len(users) > 0 && (readOnly || !rwo), nil
}

// stillBinding reports that in is a ReadWriteOnce writer that has not
// taken vol's claim yet. It cannot write until it does, and the claim's
// compare-and-set decides between it and this bind; refusing each other
// instead would leave two such writers both refused on every retry.
func stillBinding(in types.Instance, vol types.Volume) bool {
	return in.Status == types.InstanceStatusPending && beforeMain(&in) && vol.BoundClaim != types.NS(in.Namespace)+"/"+in.Name
}

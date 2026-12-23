package volume

import (
	"context"
	"errors"
	"fmt"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// isUnfinished reports whether the controller still has to work on vol. A
// volume that waits for its next attempt counts: the timer for that is only in
// memory.
func isUnfinished(vol *types.Volume) bool {
	switch vol.Status {
	case "", types.VolumeStatusPending, types.VolumeStatusProvisioning:
		return true
	case types.VolumeStatusFailed:
		return vol.StatusReason == types.VolumeReasonProvisionFailedWillRetry
	default:
		return false
	}
}

// listUnfinished lists the volumes that runed was still working on when it
// stopped. The watch doesn't report them, as nothing changes them.
func (c *volumeController) listUnfinished(ctx context.Context) ([]volumeRef, error) {
	var all []types.Volume
	if err := c.store.ListAll(ctx, types.ResourceTypeVolume, &all); err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}
	var refs []volumeRef
	for i := range all {
		if isUnfinished(&all[i]) {
			refs = append(refs, volumeRef{ns: all[i].Namespace, name: all[i].Name})
		}
	}
	return refs, nil
}

// queueUnfinished hands refs to the watch loop one by one, so that it handles
// other volumes in between.
func (c *volumeController) queueUnfinished(refs []volumeRef) {
	defer c.wg.Done()
	for _, ref := range refs {
		select {
		case c.unfinished <- ref:
		case <-c.ctx.Done():
			return
		}
	}
}

// takeUp goes on with a volume from listUnfinished. It runs on the watch loop,
// so no attempt of this process is under way.
func (c *volumeController) takeUp(ctx context.Context, ref volumeRef) {
	key := volumeKey(ref.ns, ref.name)
	c.retryMu.Lock()
	waiting := c.retryTimers[key] != nil
	c.retryMu.Unlock()
	if waiting {
		return // it was changed since the start, tried, and has its next attempt
	}
	var vol types.Volume
	err := c.store.Get(ctx, types.ResourceTypeVolume, ref.ns, ref.name, &vol)
	if errors.Is(err, store.ErrNotFound) || err == nil && !isUnfinished(&vol) {
		return
	}
	if err == nil {
		c.logger.Info("Going on with a volume that wasn't finished when runed stopped",
			log.Str("volume", key), log.Str("status", string(vol.Status)))
		err = c.resume(ctx, &vol)
	}
	if err != nil {
		c.logger.Error("Couldn't go on with a volume that wasn't finished when runed stopped",
			log.Str("volume", key), log.Err(err))
	}
}

// resume reconciles vol. An attempt that was cut off may have made its disk
// already. Provision finds that disk again; not every driver's restore does.
func (c *volumeController) resume(ctx context.Context, vol *types.Volume) error {
	if vol.Status == "" || vol.Status == types.VolumeStatusPending {
		return c.reconcile(ctx, vol)
	}
	if message := c.unrepeatableRestore(ctx, vol); message != "" {
		return c.markFailed(ctx, vol, types.VolumeReasonRestoreInterrupted, message)
	}
	// Also for Failed, as in retryProvision.
	vol.Status = types.VolumeStatusProvisioning
	return c.reconcile(ctx, vol)
}

// unrepeatableRestore says how to go on with vol if it is restored from a
// snapshot and its driver can't repeat that. If the class or the driver is
// missing it returns nothing, and the reconcile reports that.
func (c *volumeController) unrepeatableRestore(ctx context.Context, vol *types.Volume) string {
	class, err := c.resolveStorageClass(ctx, vol)
	if err != nil {
		return ""
	}
	d, err := c.driverFor(class.Driver)
	if err != nil {
		return ""
	}
	params := mergeParameters(class.Parameters, vol.Parameters)
	snapshot := params[types.RestoreFromSnapshotParam]
	if caps := d.Capabilities(); snapshot == "" || !caps.Snapshots || caps.RestoreRepeatable {
		return ""
	}
	disk := ""
	if dd, ok := driver.As[driver.DiskDescriber](d); ok {
		disk = ": " + dd.DescribeDisk(driver.OpContext{StorageClass: class, Volume: vol, Parameters: params})
	}
	return fmt.Sprintf("the restore of snapshot %s was interrupted. The cloud provider may already have a disk from that attempt%s. "+
		"The restore can't use it, so delete it there first, but only if it was created after %s: "+
		"an older one isn't from this restore and may have data that you need. "+
		"Then run `rune volume retry-provision %s -n %s`",
		snapshot, disk, vol.CreatedAt.UTC().Format("2006-01-02 15:04:05 MST"), vol.Name, vol.Namespace)
}

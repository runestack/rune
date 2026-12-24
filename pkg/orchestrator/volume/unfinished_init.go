package volume

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// unfinishedInit is what was in Volume.Initializing when the volume's record
// was deleted. Storage often outlives the record, as when a first cast fails
// and is rolled back, and then holds half an initialization. Without this, the
// next cast takes that for a service's data and doesn't finish it.
type unfinishedInit struct {
	Handle       string                      `json:"handle"`
	Initializing map[string]types.VolumeInit `json:"initializing"`
}

func unfinishedInitName(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return hex.EncodeToString(sum[:])
}

// keepUnfinishedInit remembers, for the storage of the deleted volume vol, what
// its init steps didn't finish.
func (c *volumeController) keepUnfinishedInit(ctx context.Context, vol *types.Volume) {
	_, err := c.takeUnfinishedInit(ctx, vol)
	if err == nil && len(vol.Initializing) > 0 {
		var shared bool
		if shared, err = c.storageInUse(ctx, vol.Handle, ""); err == nil && !shared {
			err = c.store.Create(ctx, types.ResourceTypeVolumeInit, "", unfinishedInitName(vol.Handle),
				&unfinishedInit{Handle: vol.Handle, Initializing: vol.Initializing})
		}
	}
	if err != nil {
		c.logger.Warn("Cannot keep a volume's unfinished initialization; a service that uses the volume again won't finish it",
			log.Str("namespace", vol.Namespace), log.Str("name", vol.Name), log.Err(err))
	}
}

// takeUnfinishedInit returns what is remembered for vol's storage and forgets
// it. It must be gone before a service can use the storage: later it would let
// init steps run on that service's data.
func (c *volumeController) takeUnfinishedInit(ctx context.Context, vol *types.Volume) (map[string]types.VolumeInit, error) {
	var kept unfinishedInit
	name := unfinishedInitName(vol.Handle)
	if err := c.store.Get(ctx, types.ResourceTypeVolumeInit, "", name, &kept); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("read the unfinished initialization of %s: %w", vol.Handle, err)
	}
	shared, err := c.storageInUse(ctx, vol.Handle, volumeKey(vol.Namespace, vol.Name))
	if err != nil {
		return nil, err
	}
	if err := c.store.Delete(ctx, types.ResourceTypeVolumeInit, "", name); err != nil {
		return nil, fmt.Errorf("take over the unfinished initialization of %s: %w", vol.Handle, err)
	}
	if shared {
		return nil, nil
	}
	return kept.Initializing, nil
}

// storageInUse reports whether a volume other than except has the storage, so
// that what is remembered about its contents may be out of date.
func (c *volumeController) storageInUse(ctx context.Context, handle, except string) (bool, error) {
	var all []types.Volume
	if err := c.store.ListAll(ctx, types.ResourceTypeVolume, &all); err != nil {
		return false, fmt.Errorf("check which volumes use %s: %w", handle, err)
	}
	for _, v := range all {
		if v.Handle == handle && volumeKey(v.Namespace, v.Name) != except {
			return true, nil
		}
	}
	return false, nil
}

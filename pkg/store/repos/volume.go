// Volume repository — namespaced CRUD over types.Volume.
package repos

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

// VolumeRepo provides CRUD over Volume resources.
type VolumeRepo struct {
	base *BaseRepo[types.Volume]
}

// NewVolumeRepo constructs a VolumeRepo.
func NewVolumeRepo(core store.Store) *VolumeRepo {
	return &VolumeRepo{
		base: NewBaseRepo[types.Volume](core, types.ResourceTypeVolume),
	}
}

// Create writes a new Volume row, populating ID, timestamps, and a default
// Pending status if the caller did not supply one.
func (r *VolumeRepo) Create(ctx context.Context, v *types.Volume) error {
	if v == nil {
		return fmt.Errorf("volume: nil")
	}
	if v.Namespace == "" {
		return fmt.Errorf("volume: namespace is required")
	}
	if v.Name == "" {
		return fmt.Errorf("volume: name is required")
	}
	if err := utils.ValidateDNS1123Name(v.Name); err != nil {
		return fmt.Errorf("volume name validation failed: %w", err)
	}
	if v.StorageClassName == "" {
		return fmt.Errorf("volume %q: storageClassName is required", v.Name)
	}
	if v.ID == "" {
		v.ID = uuid.NewString()
	}
	// The ID is adopted by id-tagging drivers (e.g. awsebs reuses an EBS
	// volume tagged with it), so it must be server-minted: the API/release
	// paths zero a client-supplied ID (types.ZeroServerOwnedVolumeFields) and
	// this mints one.
	if err := types.ValidateVolumeID(v.ID); err != nil {
		return err
	}
	now := time.Now()
	// Stamp unconditionally: CreatedAt is the server's, a client value is
	// discarded (the API/release paths also zero it via the server-owned
	// field helpers).
	v.CreatedAt = now
	v.UpdatedAt = now
	if v.Status == "" {
		v.Status = types.VolumeStatusPending
	}
	return r.base.Create(ctx, v.Namespace, v.Name, v)
}

// Get retrieves a Volume by namespace and name.
func (r *VolumeRepo) Get(ctx context.Context, namespace, name string) (*types.Volume, error) {
	if namespace == "" || name == "" {
		return nil, fmt.Errorf("volume: namespace and name are required")
	}
	return r.base.Get(ctx, namespace, name)
}

// List returns every Volume in the given namespace.
func (r *VolumeRepo) List(ctx context.Context, namespace string) ([]*types.Volume, error) {
	return r.base.List(ctx, namespace)
}

// ListAll returns every Volume across every namespace. This is the
// cross-namespace projection used by cluster-scoped operations like the
// StorageClass cascade-delete safety check.
//
// We deliberately enumerate via NamespaceRepo + per-namespace List
// rather than the underlying store.ListAll, because the in-memory test
// stores do not implement true cross-namespace listing — they treat the
// empty namespace as a literal key. Going through the namespace list
// keeps this correct on every backend.
func (r *VolumeRepo) ListAll(ctx context.Context) ([]*types.Volume, error) {
	nsRepo := NewNamespaceRepo(r.base.core)
	namespaces, err := nsRepo.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []*types.Volume
	for _, ns := range namespaces {
		if ns == nil || ns.Name == "" {
			continue
		}
		vols, err := r.base.List(ctx, ns.Name)
		if err != nil {
			// Per-namespace store quirks (e.g. namespace exists in the
			// namespace table but no volumes have ever been written under
			// it) shouldn't poison the whole cross-namespace projection.
			continue
		}
		out = append(out, vols...)
	}
	return out, nil
}

// Update writes an updated Volume, preserving CreatedAt/ID and the mark of a
// kept volume, and refreshing UpdatedAt.
func (r *VolumeRepo) Update(ctx context.Context, v *types.Volume, opts ...store.UpdateOption) error {
	if v == nil || v.Namespace == "" || v.Name == "" {
		return fmt.Errorf("volume: namespace and name are required")
	}
	def, err := r.defaultClassFor(ctx, v)
	if err != nil {
		return err
	}
	// Check and write in one transaction: a check on an earlier read would
	// let a write land after the controller started provisioning.
	var stored types.Volume
	return r.base.core.UpdateFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		if v.ID == "" {
			v.ID = stored.ID
		}
		if v.ID != stored.ID {
			return fmt.Errorf("volume %s/%s: id is immutable (have %q, got %q)", v.Namespace, v.Name, stored.ID, v.ID)
		}
		if err := types.CheckStorageClassChange(&stored, v, def); err != nil {
			return err
		}
		if v.StorageClassName == "" {
			v.StorageClassName = stored.StorageClassName
		}
		v.CreatedAt = stored.CreatedAt
		v.UpdatedAt = time.Now()
		types.CarryVolumeKept(&stored, v)
		stored = *v
		return nil
	}, opts...)
}

// CheckStorageClassChange applies types.CheckStorageClassChange with the
// current cluster default class.
func (r *VolumeRepo) CheckStorageClassChange(ctx context.Context, stored, incoming *types.Volume) error {
	def, err := r.defaultClassFor(ctx, incoming)
	if err != nil {
		return err
	}
	return types.CheckStorageClassChange(stored, incoming, def)
}

// defaultClassFor names the cluster default class when a write sets a class,
// which a class-less legacy volume may take. It reads outside any write
// transaction: a store read inside one deadlocks the lock-based stores.
func (r *VolumeRepo) defaultClassFor(ctx context.Context, incoming *types.Volume) (string, error) {
	if incoming == nil || incoming.StorageClassName == "" {
		return "", nil
	}
	var classes []types.StorageClass
	if err := r.base.core.List(ctx, types.ResourceTypeStorageClass, "", &classes); err != nil {
		return "", fmt.Errorf("look up the default storage class: %w", err)
	}
	for _, c := range classes {
		if c.Default {
			return c.Name, nil
		}
	}
	return "", nil
}

// UpdateIf is Update with a precondition on the current volume, checked
// inside the write's transaction; a check error aborts the write. The
// server-owned fields come from the stored record in that same transaction, so
// a status or handle the controller wrote since the caller read the volume is
// not rolled back; the caller's OwnedBy is kept.
func (r *VolumeRepo) UpdateIf(ctx context.Context, v *types.Volume, check func(current *types.Volume) error, opts ...store.UpdateOption) error {
	if v == nil || v.Namespace == "" || v.Name == "" {
		return fmt.Errorf("volume: namespace and name are required")
	}
	def, err := r.defaultClassFor(ctx, v)
	if err != nil {
		return err
	}
	var stored types.Volume
	entered := false
	err = r.base.core.UpdateFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		entered = true
		cur := stored
		if err := check(&cur); err != nil {
			return err
		}
		if err := types.CheckStorageClassChange(&stored, v, def); err != nil {
			return err
		}
		next := *v
		if next.StorageClassName == "" {
			next.StorageClassName = stored.StorageClassName
		}
		owner := next.OwnedBy
		types.CarryServerOwnedVolumeFields(&stored, &next)
		next.OwnedBy = owner
		next.CreatedAt = stored.CreatedAt
		next.UpdatedAt = time.Now()
		stored = next
		return nil
	}, opts...)
	if err != nil && !entered && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

// Keep marks the volume as kept on purpose, unless it is already, and returns it
// as stored. leftover is for VolumeKept.Leftover, which a later call without it
// ends.
func (r *VolumeRepo) Keep(ctx context.Context, namespace, name string, leftover bool) (*types.Volume, error) {
	return r.change(ctx, namespace, name, func(stored *types.Volume) error {
		if leftover && stored.Kept != nil || !stored.Keep(time.Now()) {
			return store.ErrSkipUpdate
		}
		stored.Kept.Leftover = leftover
		return nil
	})
}

// KeepNeeded marks the volume as VolumeKept.Needed, unless it is kept already, and
// returns it as stored.
func (r *VolumeRepo) KeepNeeded(ctx context.Context, namespace, name string) (*types.Volume, error) {
	return r.change(ctx, namespace, name, func(stored *types.Volume) error {
		if stored.Kept != nil || !stored.Keep(time.Now()) {
			return store.ErrSkipUpdate
		}
		stored.Kept.Leftover, stored.Kept.Needed = true, true
		return nil
	})
}

// EndKeep removes the mark of a kept volume if may, which can change the volume
// too, accepts it as stored. It returns the mark that it removed, or nil.
func (r *VolumeRepo) EndKeep(ctx context.Context, namespace, name string, may func(*types.Volume) bool) (ended *types.VolumeKept, err error) {
	_, err = r.change(ctx, namespace, name, func(stored *types.Volume) error {
		ended = nil
		if stored.Kept == nil || !may(stored) {
			return store.ErrSkipUpdate
		}
		ended = stored.Kept
		stored.EndKeep()
		stored.UpdatedAt = time.Now()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ended, nil
}

// SetMaker records service as the one that made the volume from its claimTemplate,
// unless another did: a release can declare the volume before any service makes
// it. It returns the volume as stored.
func (r *VolumeRepo) SetMaker(ctx context.Context, namespace, name, service string) (*types.Volume, error) {
	return r.change(ctx, namespace, name, func(stored *types.Volume) error {
		if stored.OwnerService != "" {
			return store.ErrSkipUpdate
		}
		stored.OwnerService = service
		stored.UpdatedAt = time.Now()
		return nil
	})
}

func (r *VolumeRepo) change(ctx context.Context, namespace, name string, mutate func(*types.Volume) error) (*types.Volume, error) {
	var stored types.Volume
	entered := false
	err := r.base.core.UpdateFunc(ctx, types.ResourceTypeVolume, namespace, name, &stored, func() error {
		entered = true
		return mutate(&stored)
	})
	if err != nil && !entered && errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return &stored, err
}

// Delete removes a Volume row. The orchestrator's VolumeController watches
// for the resulting DELETED event and runs the per-driver reclaim path.
func (r *VolumeRepo) Delete(ctx context.Context, namespace, name string) error {
	if namespace == "" || name == "" {
		return fmt.Errorf("volume: namespace and name are required")
	}
	return r.base.Delete(ctx, namespace, name)
}

// DeleteIf deletes the volume row only if check accepts it as stored, checked
// inside the delete's transaction; a check error aborts the delete.
func (r *VolumeRepo) DeleteIf(ctx context.Context, namespace, name string, check func(current *types.Volume) error) error {
	if namespace == "" || name == "" {
		return fmt.Errorf("volume: namespace and name are required")
	}
	var stored types.Volume
	var checkErr error
	err := r.base.core.DeleteFunc(ctx, types.ResourceTypeVolume, namespace, name, &stored, func() error {
		cur := stored
		checkErr = check(&cur)
		return checkErr
	})
	if err != nil && checkErr == nil && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

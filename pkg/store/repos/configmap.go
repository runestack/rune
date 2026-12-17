package repos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

type ConfigmapRepo struct {
	base         *BaseRepo[types.Configmap]
	configLimits store.Limits
}

type ConfigOption func(*ConfigmapRepo)

func NewConfigRepo(core store.Store, opts ...ConfigOption) *ConfigmapRepo {
	repo := &ConfigmapRepo{
		base: NewBaseRepo[types.Configmap](core, types.ResourceTypeConfigmap),
	}
	repo.configLimits = core.GetOpts().ConfigLimits
	for _, opt := range opts {
		opt(repo)
	}
	return repo
}

func WithConfigLimits(limits store.Limits) ConfigOption {
	return func(r *ConfigmapRepo) {
		r.configLimits = limits
	}
}

// List returns configs in a namespace
func (r *ConfigmapRepo) List(ctx context.Context, namespace string) ([]*types.Configmap, error) {
	return r.base.List(ctx, namespace)
}

func (r *ConfigmapRepo) Create(ctx context.Context, ref string, c *types.Configmap) error {
	pr, err := types.ParseResourceRef(ref)
	if err != nil {
		return err
	}

	if err := utils.ValidateDNS1123Name(c.Name); err != nil {
		return fmt.Errorf("configmap name validation failed: %w", err)
	}

	if err := r.validateConfigData(c.Data); err != nil {
		return err
	}

	if c.ID == "" {
		c.ID = uuid.NewString()
	}
	now := time.Now()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now

	name := c.Name
	if name == "" {
		name = pr.Name
	}
	return r.base.Create(ctx, pr.Namespace, name, c)
}

func (r *ConfigmapRepo) Get(ctx context.Context, namespace, name string) (*types.Configmap, error) {
	return r.base.Get(ctx, namespace, name)
}

func (r *ConfigmapRepo) Update(ctx context.Context, namespace, name string, c *types.Configmap, opts ...store.UpdateOption) error {
	if err := r.validateConfigData(c.Data); err != nil {
		return err
	}

	// Fetch current to compute next version and preserve creation time
	cur, err := r.base.Get(ctx, namespace, name)
	if err != nil {
		return err
	}

	c.CreatedAt = cur.CreatedAt
	c.UpdatedAt = time.Now()
	c.Version = cur.Version + 1
	return r.base.Update(ctx, namespace, name, c, opts...)
}

func (r *ConfigmapRepo) Delete(ctx context.Context, namespace, name string) error {
	return r.base.Delete(ctx, namespace, name)
}

// DeleteIf deletes the configmap only if check accepts it as stored, checked
// inside the delete's transaction; a check error aborts the delete.
func (r *ConfigmapRepo) DeleteIf(ctx context.Context, namespace, name string, check func(current *types.Configmap) error) error {
	var stored types.Configmap
	var checkErr error
	err := r.base.core.DeleteFunc(ctx, types.ResourceTypeConfigmap, namespace, name, &stored, func() error {
		cur := stored
		checkErr = check(&cur)
		return checkErr
	})
	if err != nil && checkErr == nil && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

// ListVersions returns every historical version of a configmap, newest first.
// The core store keeps each Update as a distinct version row (the same
// machinery that backs `rune secret versions`), so this just reads that history
// — configmaps are plaintext, so no decryption is involved.
func (r *ConfigmapRepo) ListVersions(ctx context.Context, namespace, name string) ([]*types.Configmap, error) {
	hist, err := r.base.core.GetHistory(ctx, types.ResourceTypeConfigmap, namespace, name)
	if err != nil {
		return nil, err
	}
	out := make([]*types.Configmap, 0, len(hist))
	for _, h := range hist {
		c, err := historyToConfigmap(h.Resource)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	// Store order is newest-first by storage timestamp; ensure strict descending
	// Version ordering for stable callers.
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out, nil
}

// GetVersionN returns a specific historical version by its user-facing integer
// Version (not the opaque store version ID).
func (r *ConfigmapRepo) GetVersionN(ctx context.Context, namespace, name string, version int) (*types.Configmap, error) {
	versions, err := r.ListVersions(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	for _, c := range versions {
		if c.Version == version {
			return c, nil
		}
	}
	return nil, fmt.Errorf("version %d of configmap %s/%s %w", version, namespace, name, store.ErrNotFound)
}

// UpdateIf is Update with a precondition on the current configmap, checked
// inside the write's transaction; a check error aborts the write.
func (r *ConfigmapRepo) UpdateIf(ctx context.Context, namespace, name string, c *types.Configmap, check func(current *types.Configmap) error, opts ...store.UpdateOption) error {
	if err := r.validateConfigData(c.Data); err != nil {
		return err
	}
	var stored types.Configmap
	entered := false
	err := r.base.core.UpdateFunc(ctx, types.ResourceTypeConfigmap, namespace, name, &stored, func() error {
		entered = true
		cur := stored
		if err := check(&cur); err != nil {
			return err
		}
		next := *c
		next.CreatedAt = stored.CreatedAt
		next.UpdatedAt = time.Now()
		next.Version = stored.Version + 1
		stored = next
		return nil
	}, opts...)
	if err != nil && !entered && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

// Rollback rewrites the configmap to the data of a prior version, producing a
// NEW version (head+1). History is retained.
func (r *ConfigmapRepo) Rollback(ctx context.Context, namespace, name string, toVersion int, opts ...store.UpdateOption) (*types.Configmap, error) {
	prior, err := r.GetVersionN(ctx, namespace, name, toVersion)
	if err != nil {
		return nil, err
	}
	cur, err := r.base.Get(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	// A rollback restores data, not ownership.
	desired := &types.Configmap{Name: name, Namespace: namespace, Data: prior.Data, OwnedBy: cur.OwnedBy}
	if err := r.Update(ctx, namespace, name, desired, opts...); err != nil {
		return nil, err
	}
	return r.Get(ctx, namespace, name)
}

// historyToConfigmap re-marshals an interface{} returned by Store.GetHistory
// into a *types.Configmap. GetHistory hands back map[string]interface{} after
// json.Unmarshal, so round-tripping through json recovers the typed shape.
func historyToConfigmap(raw interface{}) (*types.Configmap, error) {
	switch v := raw.(type) {
	case types.Configmap:
		c := v
		return &c, nil
	case *types.Configmap:
		if v == nil {
			return nil, fmt.Errorf("nil configmap in history")
		}
		return v, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("re-marshal history entry: %w", err)
	}
	var c types.Configmap
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("decode history entry: %w", err)
	}
	return &c, nil
}

func (r *ConfigmapRepo) validateConfigData(data map[string]string) error {
	var total int
	for k, v := range data {
		if len(k) > r.configLimits.MaxKeyNameLength {
			return fmt.Errorf("config key name too long: %s", k)
		}
		total += len(v)
		if total > r.configLimits.MaxObjectBytes {
			return fmt.Errorf("config data exceeds 1MiB limit")
		}
	}
	return nil
}

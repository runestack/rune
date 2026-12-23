package releasectl

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// Strays lists the resources that are stamped with rel but that rel doesn't
// list, so that nothing will ever remove them. A cast that failed on an older
// server left such behind. Those that the caller may not read are left out, and
// so are volumes that stay on purpose: kept ones, those that a service mounts, and
// those that a service of rel made, which go with that service.
func (c *Controller) Strays(ctx context.Context, rel *types.Release) ([]types.OwnerRef, error) {
	var out []types.OwnerRef
	known := rel.Cleanup()
	add := func(rt types.ResourceType, namespace, name string, owner *types.OwnedBy) {
		ref := types.OwnerRef{ResourceType: rt, Namespace: namespace, Name: name}
		// Not IsRelease: a stamp without a namespace may be that of another release
		// of the same name.
		ours := owner != nil && owner.Release == rel.Name && owner.Namespace == rel.Namespace
		if ours && !slices.Contains(known, ref) &&
			c.admission.AdmitReleaseReads(ctx, []release.PlannedChange{{Ref: ref, Action: release.ActionPrune}}) == nil {
			out = append(out, ref)
		}
	}

	services, err := c.orch.ListServices(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, s := range services {
		if s.Metadata != nil && !beingDeleted(s) {
			add(types.ResourceTypeService, s.Namespace, s.Name, s.Metadata.OwnedBy)
		}
	}
	var configs []types.Configmap
	if err := c.store.ListAll(ctx, types.ResourceTypeConfigmap, &configs); err != nil {
		return nil, err
	}
	for _, cfg := range configs {
		add(types.ResourceTypeConfigmap, cfg.Namespace, cfg.Name, cfg.OwnedBy)
	}
	var secrets []types.StoredSecret
	if err := c.store.ListAll(ctx, types.ResourceTypeSecret, &secrets); err != nil {
		return nil, err
	}
	for i := range secrets {
		add(types.ResourceTypeSecret, secrets[i].Namespace, secrets[i].Name, secrets[i].OwnedBy)
	}
	var volumes []types.Volume
	if err := c.store.ListAll(ctx, types.ResourceTypeVolume, &volumes); err != nil {
		return nil, err
	}
	for i := range volumes {
		v := &volumes[i]
		used := slices.ContainsFunc(services, func(s *types.Service) bool { return s.NeedsVolume(v) })
		if v.Kept == nil && !used && !madeByOneOf(v, known) {
			add(types.ResourceTypeVolume, v.Namespace, v.Name, v.OwnedBy)
		}
	}
	slices.SortFunc(out, func(a, b types.OwnerRef) int { return strings.Compare(a.Key(), b.Key()) })
	return c.withoutListed(ctx, rel, out)
}

func madeByOneOf(v *types.Volume, refs []types.OwnerRef) bool {
	return slices.ContainsFunc(refs, func(ref types.OwnerRef) bool {
		return ref.ResourceType == types.ResourceTypeService && ref.Namespace+"/"+ref.Name == v.OwnerService
	})
}

// withoutListed leaves out of refs what the release lists now. A cast lists what
// it creates before it creates it, and may have started after rel was read.
func (c *Controller) withoutListed(ctx context.Context, rel *types.Release, refs []types.OwnerRef) ([]types.OwnerRef, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	now, err := c.releases.GetByName(ctx, rel.Namespace, rel.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(refs, func(ref types.OwnerRef) bool { return slices.Contains(now.Cleanup(), ref) }), nil
}

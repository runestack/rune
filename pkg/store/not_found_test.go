package store

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/runestack/rune/pkg/types"
)

// Callers decide that a resource is gone with errors.Is(err, ErrNotFound), so
// every store must wrap it for a missing key, whether the namespace exists.
func TestStores_AMissingKeyWrapsErrNotFound(t *testing.T) {
	ctx := context.Background()
	ops := map[string]func(s Store, ns string) error{
		"get": func(s Store, ns string) error {
			return s.Get(ctx, types.ResourceTypeService, ns, "missing", &types.Service{})
		},
		"update": func(s Store, ns string) error {
			return s.Update(ctx, types.ResourceTypeService, ns, "missing", &types.Service{Name: "missing", Namespace: ns})
		},
		"delete": func(s Store, ns string) error {
			return s.Delete(ctx, types.ResourceTypeService, ns, "missing")
		},
		"update func": func(s Store, ns string) error {
			return s.UpdateFunc(ctx, types.ResourceTypeService, ns, "missing", &types.Service{}, func() error { return nil })
		},
		"delete func": func(s Store, ns string) error {
			return s.DeleteFunc(ctx, types.ResourceTypeService, ns, "missing", &types.Service{}, func() error { return nil })
		},
		"get of a type never written": func(s Store, ns string) error {
			return s.Get(ctx, types.ResourceTypeVolume, ns, "missing", &types.Volume{})
		},
		"transaction delete": func(s Store, ns string) error {
			return s.Transaction(ctx, func(tx Transaction) error {
				return tx.Delete(types.ResourceTypeService, ns, "missing")
			})
		},
	}
	for storeName, s := range deleteFuncStores(t) {
		seedService(t, s, "other", 1)
		for _, ns := range []string{"ns", "empty"} {
			for opName, op := range ops {
				if storeName == "memory" && opName == "transaction delete" {
					continue // the memory store has no transactions
				}
				err := op(s, ns)
				assert.True(t, errors.Is(err, ErrNotFound), "%s %s in %s: %v", storeName, opName, ns, err)
			}
		}
	}
}

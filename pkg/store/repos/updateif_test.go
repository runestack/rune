package repos

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// UpdateIf reports ErrNotFound only when the record is absent. A failed
// check is passed through as-is, even when its text says "not found", so a
// caller never mistakes it for an absent record and creates over it.
func TestUpdateIf_NotFoundIsTyped(t *testing.T) {
	ctx := context.Background()
	notFoundText := errors.New("key not found in the KEK ring")
	refuse := func(*types.OwnedBy) error { return notFoundText }

	secrets := newTestSecretRepo()
	configs := NewConfigRepo(store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	}))
	volumes := NewVolumeRepo(store.NewTestStore())

	sec := &types.Secret{Name: "s", Namespace: "default", Type: "static"}
	cm := &types.Configmap{Name: "c", Namespace: "default"}
	vol := &types.Volume{Name: "v", Namespace: "default", StorageClassName: "local"}
	updates := map[string]func(check func(*types.OwnedBy) error) error{
		"secret": func(check func(*types.OwnedBy) error) error {
			return secrets.UpdateIf(ctx, "default", "s", sec, func(cur *types.Secret) error { return check(cur.OwnedBy) })
		},
		"configmap": func(check func(*types.OwnedBy) error) error {
			return configs.UpdateIf(ctx, "default", "c", cm, func(cur *types.Configmap) error { return check(cur.OwnedBy) })
		},
		"volume": func(check func(*types.OwnedBy) error) error {
			return volumes.UpdateIf(ctx, vol, func(cur *types.Volume) error { return check(cur.OwnedBy) })
		},
	}
	for name, update := range updates {
		assert.ErrorIs(t, update(refuse), ErrNotFound, "%s absent", name)
	}

	require.NoError(t, secrets.Create(ctx, &types.Secret{Name: "s", Namespace: "default", Type: "static"}))
	require.NoError(t, configs.Create(ctx, "configmap:c.default.rune", &types.Configmap{Name: "c", Namespace: "default"}))
	require.NoError(t, volumes.Create(ctx, &types.Volume{Name: "v", Namespace: "default", StorageClassName: "local"}))
	for name, update := range updates {
		err := update(refuse)
		assert.ErrorIs(t, err, notFoundText, name)
		assert.NotErrorIs(t, err, ErrNotFound, "%s exists; the check failed", name)
	}
}

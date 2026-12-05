package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// The admin registry bootstrap rewrites a secret's data; a runeset that owns
// the secret must still own it afterwards.
func TestBootstrapRegistrySecret_KeepsTheOwner(t *testing.T) {
	ctx := context.Background()
	kek, err := crypto.RandomBytes(32)
	require.NoError(t, err)
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes: kek, SecretEncryptionEnabled: true,
		SecretLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	secRepo := repos.NewSecretRepo(st)
	owner := &types.OwnedBy{Release: "infra", Namespace: "system", Manager: types.ManagerRuneset}
	require.NoError(t, secRepo.Create(ctx, &types.Secret{
		Name: "registry-auth", Namespace: "system", Type: "static",
		Data: map[string]string{"user": "old"}, OwnedBy: owner,
	}))

	svc := NewAdminService(st, log.GetDefaultLogger())
	require.NoError(t, svc.bootstrapRegistrySecret(ctx, secRepo, "system", "registry-auth",
		map[string]string{"user": "new"}, false, "update"))

	got, err := secRepo.Get(ctx, "system", "registry-auth")
	require.NoError(t, err)
	require.Equal(t, "new", got.Data["user"])
	require.Equal(t, owner, got.OwnedBy)
}

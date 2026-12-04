package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var releaseStamp = &types.OwnedBy{Release: "app", Namespace: "prod", Manager: types.ManagerRuneset}

// Update, patch and rollback build the new object from the request, which
// carries no owner. Each must keep the release stamp, or the owning release
// sees the secret as replaced and its next cast conflicts.
func TestSecretWritesKeepTheReleaseStamp(t *testing.T) {
	ctx := context.Background()
	svc := newSecretServiceForTest(t)
	_, err := svc.CreateSecret(ctx, &generated.CreateSecretRequest{
		Secret:          &generated.Secret{Name: "creds", Namespace: "prod", Type: "static", Data: map[string]string{"k": "v1"}},
		EnsureNamespace: true,
	})
	require.NoError(t, err)
	cur, err := svc.repo.Get(ctx, "prod", "creds")
	require.NoError(t, err)
	cur.OwnedBy = releaseStamp
	require.NoError(t, svc.repo.Update(ctx, "prod", "creds", cur))

	stamped := func(step string) {
		t.Helper()
		got, err := svc.repo.Get(ctx, "prod", "creds")
		require.NoError(t, err)
		assert.Equal(t, releaseStamp, got.OwnedBy, "after %s", step)
	}
	_, err = svc.UpdateSecret(ctx, &generated.UpdateSecretRequest{Secret: &generated.Secret{
		Name: "creds", Namespace: "prod", Type: "static", Data: map[string]string{"k": "v2"}}})
	require.NoError(t, err)
	stamped("update")
	_, err = svc.PatchSecret(ctx, &generated.PatchSecretRequest{Name: "creds", Namespace: "prod", Set: map[string]string{"k": "v3"}})
	require.NoError(t, err)
	stamped("patch")
	_, err = svc.RollbackSecret(ctx, &generated.RollbackSecretRequest{Name: "creds", Namespace: "prod", ToVersion: 1})
	require.NoError(t, err)
	stamped("rollback")
}

func TestConfigmapWritesKeepTheReleaseStamp(t *testing.T) {
	ctx := context.Background()
	svc := NewConfigmapService(store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	}), log.GetDefaultLogger())
	_, err := svc.CreateConfigmap(ctx, &generated.CreateConfigmapRequest{
		Configmap:       &generated.Configmap{Name: "cfg", Namespace: "prod", Data: map[string]string{"k": "v1"}},
		EnsureNamespace: true,
	})
	require.NoError(t, err)
	cur, err := svc.repo.Get(ctx, "prod", "cfg")
	require.NoError(t, err)
	cur.OwnedBy = releaseStamp
	require.NoError(t, svc.repo.Update(ctx, "prod", "cfg", cur))

	stamped := func(step string) {
		t.Helper()
		got, err := svc.repo.Get(ctx, "prod", "cfg")
		require.NoError(t, err)
		assert.Equal(t, releaseStamp, got.OwnedBy, "after %s", step)
	}
	_, err = svc.UpdateConfigmap(ctx, &generated.UpdateConfigmapRequest{Configmap: &generated.Configmap{
		Name: "cfg", Namespace: "prod", Data: map[string]string{"k": "v2"}}})
	require.NoError(t, err)
	stamped("update")
	_, err = svc.PatchConfigmap(ctx, &generated.PatchConfigmapRequest{Name: "cfg", Namespace: "prod", Set: map[string]string{"k": "v3"}})
	require.NoError(t, err)
	stamped("patch")
	_, err = svc.RollbackConfigmap(ctx, &generated.RollbackConfigmapRequest{Name: "cfg", Namespace: "prod", ToVersion: 1})
	require.NoError(t, err)
	stamped("rollback")
}

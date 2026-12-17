package repos

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

// failingStore fails every transactional read with failure.
type failingStore struct {
	*store.TestStore
	failure error
}

func (s *failingStore) UpdateFunc(context.Context, types.ResourceType, string, string, interface{}, func() error, ...store.UpdateOption) error {
	return s.failure
}

func (s *failingStore) DeleteFunc(context.Context, types.ResourceType, string, string, interface{}, func() error, ...store.UpdateOption) error {
	return s.failure
}

// The conditional writes report ErrNotFound only for a missing record. A
// store failure is passed through, even worded "not found" as Badger words a
// missing value-log file, so no caller takes it as the record being gone.
func TestConditionalWrites_OnlyAMissingRecordIsNotFound(t *testing.T) {
	ctx := context.Background()
	writes := func(st store.Store) map[string]func() error {
		limits := store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}
		secrets := NewSecretRepo(st, WithKEKBytes(make([]byte, 32)), WithSecretLimits(limits))
		configs, volumes, releases := NewConfigRepo(st), NewVolumeRepo(st), NewReleaseRepo(st)
		accept := func() error { return nil }
		return map[string]func() error{
			"secret update": func() error {
				return secrets.UpdateIf(ctx, "default", "x", &types.Secret{Name: "x", Namespace: "default", Type: "static"}, func(*types.Secret) error { return accept() })
			},
			"configmap update": func() error {
				return configs.UpdateIf(ctx, "default", "x", &types.Configmap{Name: "x", Namespace: "default"}, func(*types.Configmap) error { return accept() })
			},
			"volume update": func() error {
				return volumes.UpdateIf(ctx, &types.Volume{Name: "x", Namespace: "default", StorageClassName: "local"}, func(*types.Volume) error { return accept() })
			},
			"release update": func() error {
				return releases.UpdateFunc(ctx, "default", "x", func(*types.Release) error { return accept() })
			},
			"secret delete": func() error {
				return secrets.DeleteIf(ctx, "default", "x", func(*types.Secret) error { return accept() })
			},
			"configmap delete": func() error {
				return configs.DeleteIf(ctx, "default", "x", func(*types.Configmap) error { return accept() })
			},
			"volume delete": func() error {
				return volumes.DeleteIf(ctx, "default", "x", func(*types.Volume) error { return accept() })
			},
			"release delete": func() error {
				return releases.DeleteIf(ctx, "default", "x", func(*types.Release) error { return accept() })
			},
		}
	}

	for name, write := range writes(store.NewTestStore()) {
		assert.ErrorIs(t, write(), ErrNotFound, "%s of a missing record", name)
	}
	failure := errors.New("file with ID: 3 not found")
	for name, write := range writes(&failingStore{TestStore: store.NewTestStore(), failure: failure}) {
		err := write()
		assert.ErrorIs(t, err, failure, name)
		assert.NotErrorIs(t, err, ErrNotFound, "%s: a store failure is not a missing record", name)
	}
}

// A version that does not exist is a missing record.
func TestGetVersionN_AMissingVersionIsNotFound(t *testing.T) {
	ctx := context.Background()
	limits := store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256}
	st := store.NewTestStoreWithOptions(store.StoreOptions{ConfigLimits: limits})
	secrets := NewSecretRepo(st, WithKEKBytes(make([]byte, 32)), WithSecretLimits(limits))
	configs := NewConfigRepo(st)
	assert.NoError(t, secrets.Create(ctx, &types.Secret{Name: "s", Namespace: "default", Type: "static"}))
	assert.NoError(t, configs.Create(ctx, "configmap:c.default.rune", &types.Configmap{Name: "c", Namespace: "default"}))

	_, err := secrets.GetVersionN(ctx, "default", "s", 99)
	assert.ErrorIs(t, err, store.ErrNotFound, "secret")
	_, err = configs.GetVersionN(ctx, "default", "c", 99)
	assert.ErrorIs(t, err, store.ErrNotFound, "configmap")
}

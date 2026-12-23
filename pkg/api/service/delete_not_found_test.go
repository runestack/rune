package service

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc/codes"
)

// errCorruptRead is Badger's wording for a missing value-log file: a failed
// read whose text says "not found", which a delete must not report as
// NotFound.
var errCorruptRead = errors.New("file with ID: 3 not found")

// corruptStore fails every read, change and delete of one resource type.
type corruptStore struct {
	store.Store
	rt types.ResourceType
}

func (s *corruptStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}) error {
	if rt == s.rt {
		return errCorruptRead
	}
	return s.Store.Get(ctx, rt, ns, name, target)
}

func (s *corruptStore) Delete(ctx context.Context, rt types.ResourceType, ns, name string) error {
	if rt == s.rt {
		return errCorruptRead
	}
	return s.Store.Delete(ctx, rt, ns, name)
}

func (s *corruptStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == s.rt {
		return errCorruptRead
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

func (s *corruptStore) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	if rt == s.rt {
		return errCorruptRead
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

func newSecretTestStore(t *testing.T) store.Store {
	t.Helper()
	kek, err := crypto.RandomBytes(32)
	if err != nil {
		t.Fatal(err)
	}
	return store.NewTestStoreWithOptions(store.StoreOptions{
		KEKBytes:                kek,
		SecretEncryptionEnabled: true,
		SecretLimits:            store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
}

func newVolumeTestStore() store.Store {
	return store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
}

func TestDeleteSecret_NotFoundOnlyForAMissingSecret(t *testing.T) {
	ctx := context.Background()
	req := &generated.DeleteSecretRequest{Name: "nope", Namespace: "ns"}

	_, err := NewSecretService(newSecretTestStore(t), log.GetDefaultLogger()).DeleteSecret(ctx, req)
	wantCode(t, err, codes.NotFound)

	corrupt := &corruptStore{Store: newSecretTestStore(t), rt: types.ResourceTypeSecret}
	_, err = NewSecretService(corrupt, log.GetDefaultLogger()).DeleteSecret(ctx, req)
	wantCode(t, err, codes.Internal)
}

func TestDeleteVolume_ACorruptReadIsNotNotFound(t *testing.T) {
	ctx := context.Background()
	for _, force := range []bool{false, true} {
		corrupt := &corruptStore{Store: newVolumeTestStore(), rt: types.ResourceTypeVolume}
		_, err := NewVolumeService(corrupt, log.GetDefaultLogger()).DeleteVolume(ctx,
			&generated.DeleteVolumeRequest{Name: "data", Namespace: "ns", Force: force})
		if errors.Is(err, errCorruptRead) {
			t.Fatalf("force=%v: store error leaked unwrapped: %v", force, err)
		}
		wantCode(t, err, codes.Internal)

		_, err = NewVolumeService(newVolumeTestStore(), log.GetDefaultLogger()).DeleteVolume(ctx,
			&generated.DeleteVolumeRequest{Name: "nope", Namespace: "ns", Force: force})
		wantCode(t, err, codes.NotFound)
	}
}

// The fenced delete reads the volume, marks it Released, then deletes the
// row. A corrupt read at the last step is Internal too.
func TestDeleteVolume_ACorruptDeleteAfterTheFenceIsNotNotFound(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	svc2 := NewVolumeService(&corruptDeleteOnly{Store: svc.store}, log.GetDefaultLogger())
	_, err := svc2.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.Internal)
}

// corruptDeleteOnly fails only DeleteFunc on volumes.
type corruptDeleteOnly struct{ store.Store }

func (s *corruptDeleteOnly) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		return errCorruptRead
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

func TestDeleteStorageClass_NotFoundOnlyForAMissingClass(t *testing.T) {
	ctx := context.Background()
	req := &generated.DeleteStorageClassRequest{Name: "nope", Cascade: true}

	_, err := NewStorageClassService(newVolumeTestStore(), log.GetDefaultLogger()).DeleteStorageClass(ctx, req)
	wantCode(t, err, codes.NotFound)

	corrupt := &corruptStore{Store: newVolumeTestStore(), rt: types.ResourceTypeStorageClass}
	_, err = NewStorageClassService(corrupt, log.GetDefaultLogger()).DeleteStorageClass(ctx, req)
	wantCode(t, err, codes.Internal)
}

// corruptFenceWrite fails only UpdateFunc on volumes: the write that marks
// the volume Released before the delete.
type corruptFenceWrite struct{ store.Store }

func (s *corruptFenceWrite) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		return errCorruptRead
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

func TestDeleteVolume_ACorruptFenceWriteIsNotNotFound(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	svc2 := NewVolumeService(&corruptFenceWrite{Store: svc.store}, log.GetDefaultLogger())
	_, err := svc2.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.Internal)
}

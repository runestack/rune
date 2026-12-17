package releasectl

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/crypto"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conflictStore is a Badger store that commits a competing write inside the
// first attempt of the next UpdateFunc, after the attempt has read the key.
// Badger then rejects that attempt's commit and runs it again on a fresh
// read, which is the retry a real concurrent writer causes.
type conflictStore struct {
	*store.BadgerStore
	inject func()
	// injectFor, when set, holds inject for an UpdateFunc of that type,
	// after injectSkip of them.
	injectFor  types.ResourceType
	injectSkip int
	// beforeDeleteFunc, when set, runs once before the next DeleteFunc, of
	// type deleteFuncFor if that is set.
	beforeDeleteFunc func()
	deleteFuncFor    types.ResourceType
	// deleteFuncErr, when set, fails the next DeleteFunc.
	deleteFuncErr error
	// getErr, when set, fails reads of type getErrFor after the first
	// getsOK of them.
	getErr    error
	getErrFor types.ResourceType
	getsOK    int
}

func (s *conflictStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}) error {
	if rt == s.getErrFor && s.getErr != nil {
		if s.getsOK == 0 {
			return s.getErr
		}
		s.getsOK--
	}
	return s.BadgerStore.Get(ctx, rt, ns, name, target)
}

func (s *conflictStore) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	if f := s.beforeDeleteFunc; f != nil && (s.deleteFuncFor == "" || s.deleteFuncFor == rt) {
		s.beforeDeleteFunc = nil
		f()
	}
	if err := s.deleteFuncErr; err != nil {
		s.deleteFuncErr = nil
		return err
	}
	return s.BadgerStore.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

func (s *conflictStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if s.injectFor != "" && rt == s.injectFor && s.injectSkip > 0 {
		s.injectSkip--
		return s.BadgerStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
	}
	if s.injectFor != "" && rt != s.injectFor {
		return s.BadgerStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
	}
	return s.BadgerStore.UpdateFunc(ctx, rt, ns, name, target, func() error {
		if inject := s.inject; inject != nil {
			s.inject = nil
			inject()
		}
		return mutate()
	}, opts...)
}

// storeOrchestrator keeps services in the store, as the real orchestrator
// does, so service writes go through the store's UpdateFunc.
type storeOrchestrator struct {
	*orchestrator.FakeOrchestrator
	st store.Store
	// deleteErr, when set, fails the next DeleteService.
	deleteErr error
}

func (o *storeOrchestrator) GetService(ctx context.Context, ns, name string) (*types.Service, error) {
	var svc types.Service
	if err := o.st.Get(ctx, types.ResourceTypeService, ns, name, &svc); err != nil {
		return nil, err
	}
	return &svc, nil
}

func (o *storeOrchestrator) CreateService(ctx context.Context, svc *types.Service) error {
	return o.st.Create(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, svc)
}

func (o *storeOrchestrator) UpdateServiceFunc(ctx context.Context, ns, name string, mutate func(*types.Service) error) error {
	var fresh types.Service
	var rejected error
	err := o.st.UpdateFunc(ctx, types.ResourceTypeService, ns, name, &fresh, func() error {
		// As the real orchestrator does: a mutate's own error is never
		// mistaken for absence, however it is worded.
		rejected = mutate(&fresh)
		return rejected
	})
	if rejected != nil {
		return rejected
	}
	if err != nil && errors.Is(err, store.ErrNotFound) {
		return orchestrator.ErrServiceNotFound
	}
	return err
}

// DeleteService marks the service for deletion as the real orchestrator
// does, with the precondition checked inside the write.
func (o *storeOrchestrator) DeleteService(ctx context.Context, req *types.DeletionRequest) (*types.DeletionResponse, error) {
	if err := o.deleteErr; err != nil {
		o.deleteErr = nil
		return nil, err
	}
	var fresh types.Service
	var rejected error
	already := false
	err := o.st.UpdateFunc(ctx, types.ResourceTypeService, req.Namespace, req.Name, &fresh, func() error {
		already = false
		if fresh.Metadata == nil {
			fresh.Metadata = &types.ServiceMetadata{}
		}
		if fresh.Metadata.DeletionTimestamp != nil {
			already = true
			return store.ErrSkipUpdate
		}
		if req.Precondition != nil {
			if rejected = req.Precondition(&fresh); rejected != nil {
				return rejected
			}
		}
		now := time.Now()
		fresh.Metadata.DeletionTimestamp = &now
		return nil
	})
	if rejected != nil {
		return nil, rejected
	}
	if err != nil && errors.Is(err, store.ErrNotFound) {
		return nil, orchestrator.ErrServiceNotFound
	}
	return &types.DeletionResponse{Status: "in_progress", AlreadyDeleting: already}, err
}

func newConflictController(t *testing.T) (*Controller, *conflictStore) {
	t.Helper()
	kek, err := crypto.RandomBytes(32)
	require.NoError(t, err)
	bs := store.NewBadgerStoreWithOptions(log.NewTestLogger(), store.StoreOptions{
		ConfigLimits:            store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
		SecretLimits:            store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
		KEKBytes:                kek,
		SecretEncryptionEnabled: true,
	})
	require.NoError(t, bs.Open(t.TempDir()))
	t.Cleanup(func() { _ = bs.Close() })
	cs := &conflictStore{BadgerStore: bs}
	orch := &storeOrchestrator{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), st: cs}
	return NewController(orch, cs, log.NewTestLogger()), cs
}

// A restart lands between the cast's read and its write: it moves the
// service to generation 9 and stamps new instances there. The cast must
// derive its counters from the restart's record, not its own earlier read,
// or the template generation goes back to 9 and the restart's instances can
// never be classified outdated again.
func TestApply_ServiceRetriesOnTheFreshRecordAfterAConflict(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	stamp := appStamp
	require.NoError(t, cs.Create(ctx, types.ResourceTypeService, "default", "web", &types.Service{
		ID: "web-id", Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1,
		Metadata: &types.ServiceMetadata{Generation: 8, TemplateGeneration: 8, OwnedBy: &stamp},
	}))
	cs.inject = func() {
		var svc types.Service
		require.NoError(t, cs.Get(ctx, types.ResourceTypeService, "default", "web", &svc))
		svc.Metadata.Generation, svc.Metadata.TemplateGeneration = 9, 9
		require.NoError(t, cs.Update(ctx, types.ResourceTypeService, "default", "web", &svc))
	}

	ref := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp, p: Payloads{Services: map[string]*types.Service{
		ref.Key(): {Name: "web", Namespace: "default", Image: "nginx:2", Scale: 1},
	}}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref, Action: release.ActionUpdate}))

	var got types.Service
	require.NoError(t, cs.Get(ctx, types.ResourceTypeService, "default", "web", &got))
	assert.Equal(t, "nginx:2", got.Image)
	assert.Greater(t, got.Metadata.TemplateGeneration, int64(9), "the template never goes back past the restart")
	assert.Equal(t, "web-id", got.ID)
	require.NotNil(t, a.pre[ref.Key()].Service)
	assert.Equal(t, int64(9), a.pre[ref.Key()].Service.Metadata.Generation,
		"the pre-image is the record the committed attempt replaced")
	payload := a.p.Services[ref.Key()]
	assert.Empty(t, payload.ID, "each attempt starts from a copy of the payload, so nothing carries into it")
}

// An API edit lands between the cast's read and its write. The cast's write
// must number its version after the edit's, and its pre-image must be the
// edit, so an --atomic revert restores what was really there.
func TestApply_ConfigmapRetriesOnTheFreshRecordAfterAConflict(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	stamp := appStamp
	cm := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "cfg"}
	require.NoError(t, c.configs.Create(ctx, cmRef(cm), &types.Configmap{Name: "cfg", Namespace: "default",
		Data: map[string]string{"k": "v1"}, OwnedBy: &stamp}))
	editVersion := 0
	cs.inject = func() {
		cur, err := c.configs.Get(ctx, "default", "cfg")
		require.NoError(t, err)
		cur.Data = map[string]string{"k": "edited"}
		require.NoError(t, c.configs.Update(ctx, "default", "cfg", cur))
		edited, err := c.configs.Get(ctx, "default", "cfg")
		require.NoError(t, err)
		editVersion = edited.Version
	}

	a := &applier{c: c, stamp: appStamp, p: Payloads{Configmaps: map[string]*types.Configmap{
		cm.Key(): {Name: "cfg", Namespace: "default", Data: map[string]string{"k": "cast"}},
	}}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: cm, Action: release.ActionUpdate}))

	got, err := c.configs.Get(ctx, "default", "cfg")
	require.NoError(t, err)
	assert.Equal(t, "cast", got.Data["k"])
	assert.Equal(t, editVersion+1, got.Version, "numbered after the edit's version, not the stale read's")
	require.NotNil(t, a.pre[cm.Key()].Configmap)
	assert.Equal(t, "edited", a.pre[cm.Key()].Configmap.Data["k"], "the pre-image is what the write replaced")
}

// Only an absent release is "no release". A store error, including one from a
// store that is shutting down, must fail the cast: planning it as a first
// install would cast over the release that exists.
func TestRecords_OnlyNotFoundIsAbsent(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	recs := &records{repo: c.releases}

	rel, found, err := recs.Get(ctx, "default", "app")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, rel)

	cs.getErr, cs.getErrFor = errors.New("file with ID: 3 not found"), types.ResourceTypeRelease
	_, _, err = recs.Get(ctx, "default", "app")
	assert.Error(t, err, "a failed read worded \"not found\" is not an absent release")
	cs.getErr = nil

	require.NoError(t, cs.Close())
	_, found, err = recs.Get(ctx, "default", "app")
	assert.Error(t, err, "a closed store is not an absent release")
	assert.False(t, found)
	assert.Error(t, recs.Save(ctx, &types.Release{Name: "app", Namespace: "default"}, 0))
}

// The cast's class check takes only a missing volume as "the cast creates
// it". A store that fails after planning read the volume fails the cast
// before anything is recorded.
func TestCast_ClassCheckFailsOnAVolumeLookupError(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	cs.getErr = errors.New("file with ID: 3 not found") // Badger's missing value-log file
	cs.getErrFor = types.ResourceTypeVolume
	cs.getsOK = 1 // planning's lookup succeeds; the class check's fails

	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	_, _, err := c.Cast(ctx, release.ReleaseSpec{Name: "app", Namespace: "default",
		Resources: []release.DesiredResource{{Ref: vol}}},
		Payloads{Volumes: map[string]*types.Volume{vol.Key(): {Name: "data", Namespace: "default", StorageClassName: "local", Size: "1Gi"}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file with ID: 3 not found")
	_, found, gerr := (&records{repo: c.releases}).Get(ctx, "default", "app")
	require.NoError(t, gerr)
	assert.False(t, found, "nothing was recorded")
}

// An operator's delete lands inside a rollback's write, after it read the
// service. The rollback must see it on the retry and leave the service
// Deleted, not set it back to a status the dataplane serves.
func TestRevert_ADeleteInsideItsWriteStands(t *testing.T) {
	c, cs := newConflictController(t)
	ctx := context.Background()
	require.NoError(t, c.orch.CreateService(ctx, stateService("STABLE-ID", "nginx:1", 1)))

	ref := svcRef("default", "web")
	a := &applier{c: c, stamp: appStamp, p: Payloads{Services: map[string]*types.Service{
		ref.Key(): stateService("FRESH", "nginx:2", 1),
	}}}
	require.NoError(t, a.Apply(ctx, release.PlannedChange{Ref: ref}))

	cs.inject = func() {
		var cur types.Service
		require.NoError(t, cs.BadgerStore.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &cur, func() error {
			now := time.Now()
			cur.Metadata.DeletionTimestamp = &now
			cur.Status = types.ServiceStatusDeleted
			return nil
		}))
	}
	require.NoError(t, a.Revert(ctx, ref))
	require.Nil(t, cs.inject, "the delete never landed")

	after, err := c.orch.GetService(ctx, "default", "web")
	require.NoError(t, err)
	require.NotNil(t, after.Metadata.DeletionTimestamp)
	require.Equal(t, types.ServiceStatusDeleted, after.Status)
	require.Equal(t, "nginx:2", after.Image, "a rollback has nothing to restore on a service that is going away")
}

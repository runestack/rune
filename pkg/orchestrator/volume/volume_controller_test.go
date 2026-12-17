package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver/local"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupVolumeController wires a controller against an in-memory store and
// the in-tree "local" driver pointed at a temp directory. Each test gets
// its own driver root so we don't trip the global driver cache between
// tests sharing the same controller.
func setupVolumeController(t *testing.T) (context.Context, context.CancelFunc, *store.TestStore, Controller, string) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	testStore := store.NewTestStore()

	root := t.TempDir()
	controller, err := NewController(Options{
		Store:  testStore,
		Logger: log.NewLogger(),
		DriverConfigs: map[string]map[string]any{
			local.DriverNameLocal: {
				"localVolumeRoot": root,
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, controller.Start(ctx))

	t.Cleanup(func() {
		_ = controller.Stop()
		cancel()
	})
	return ctx, cancel, testStore, controller, root
}

// putStorageClass seeds a StorageClass row directly via Create.
func putStorageClass(t *testing.T, s *store.TestStore, name, driverName string) {
	t.Helper()
	class := &types.StorageClass{
		ID:        "sc-" + name,
		Name:      name,
		Driver:    driverName,
		CreatedAt: time.Now().UTC(),
	}
	require.NoError(t, s.Create(context.Background(), types.ResourceTypeStorageClass, "", name, class))
}

// waitFor polls fn until it returns nil or the deadline expires. Eventual
// status flips from the controller arrive on a goroutine, so the test
// must spin instead of asserting synchronously.
func waitFor(t *testing.T, timeout time.Duration, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := fn(); err == nil {
			return
		} else {
			lastErr = err
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("waitFor timed out: %v", lastErr)
}

// loadVolume helpfully fetches the latest stored copy so tests can read
// status transitions back.
func loadVolume(t *testing.T, s *store.TestStore, ns, name string) *types.Volume {
	t.Helper()
	var v types.Volume
	require.NoError(t, s.Get(context.Background(), types.ResourceTypeVolume, ns, name, &v))
	return &v
}

func TestVolumeController_ProvisionsOnCreate(t *testing.T) {
	ctx, _, ts, _, root := setupVolumeController(t)
	putStorageClass(t, ts, "sc-1", local.DriverNameLocal)

	vol := &types.Volume{
		ID:               "v-1",
		Name:             "data",
		Namespace:        "default",
		StorageClassName: "sc-1",
		Size:             "1Mi",
		AccessMode:       types.AccessModeRWO,
		ReclaimPolicy:    types.ReclaimPolicyDelete,
		Status:           types.VolumeStatusPending,
		CreatedAt:        time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusAvailable {
			return errors.New("not yet available: " + string(got.Status))
		}
		if got.Handle == "" {
			return errors.New("handle is empty")
		}
		return nil
	})

	got := loadVolume(t, ts, vol.Namespace, vol.Name)
	expectedDir := filepath.Join(root, vol.Namespace, vol.Name)
	assert.Equal(t, expectedDir, got.Handle, "handle should be the volume directory")
	if _, err := os.Stat(got.Handle); err != nil {
		t.Fatalf("handle directory was not created: %v", err)
	}
}

func TestVolumeController_FailsOnMissingStorageClass(t *testing.T) {
	ctx, _, ts, _, _ := setupVolumeController(t)

	vol := &types.Volume{
		ID:               "v-2",
		Name:             "orphan",
		Namespace:        "default",
		StorageClassName: "no-such-class",
		AccessMode:       types.AccessModeRWO,
		Status:           types.VolumeStatusPending,
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusFailed {
			return errors.New("not yet failed: " + string(got.Status))
		}
		return nil
	})

	got := loadVolume(t, ts, vol.Namespace, vol.Name)
	assert.Equal(t, "StorageClassMissing", got.StatusReason)
	assert.NotEmpty(t, got.Message)
	assert.Empty(t, got.Handle, "no handle when class lookup failed")
}

// TestVolumeController_StampsDefaultClassOnEmpty is the regression test for
// #103: a volume created without a storageClassName (e.g. from a claimTemplate
// that omits it) must have the resolved cluster-default class STAMPED onto the
// record once provisioned. Before the fix the volume provisioned fine but its
// StorageClassName stayed empty, so the node agent refused to mount it forever
// ("volume ... has no storageClassName").
func TestVolumeController_StampsDefaultClassOnEmpty(t *testing.T) {
	ctx, _, ts, _, _ := setupVolumeController(t)
	// The controller seeds the built-in "local" class (Default: true) on Start,
	// so the cluster-default the empty storageClassName resolves to is "local".

	vol := &types.Volume{
		ID:        "v-classless",
		Name:      "data-clickhouse-0",
		Namespace: "observability",
		// StorageClassName intentionally empty — the claimTemplate omitted it.
		Size:          "1Mi",
		AccessMode:    types.AccessModeRWO,
		ReclaimPolicy: types.ReclaimPolicyDelete,
		Status:        types.VolumeStatusPending,
		CreatedAt:     time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusAvailable {
			return errors.New("not yet available: " + string(got.Status))
		}
		return nil
	})

	got := loadVolume(t, ts, vol.Namespace, vol.Name)
	// The crux: the persisted record now carries the resolved default class,
	// so the agent's bringUp check (StorageClassName == "") passes.
	assert.Equal(t, "local", got.StorageClassName,
		"resolved default class must be stamped onto the volume record")
	assert.NotEmpty(t, got.Handle, "volume should have provisioned")
}

func TestVolumeController_ReclaimsOnDeleteWithDeletePolicy(t *testing.T) {
	ctx, _, ts, _, root := setupVolumeController(t)
	putStorageClass(t, ts, "sc-2", local.DriverNameLocal)

	vol := &types.Volume{
		ID:               "v-3",
		Name:             "ephemeral",
		Namespace:        "default",
		StorageClassName: "sc-2",
		AccessMode:       types.AccessModeRWO,
		ReclaimPolicy:    types.ReclaimPolicyDelete,
		Status:           types.VolumeStatusPending,
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	// Wait for provision.
	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusAvailable {
			return errors.New("not yet available")
		}
		return nil
	})
	provisioned := loadVolume(t, ts, vol.Namespace, vol.Name)
	require.NotEmpty(t, provisioned.Handle)

	// Delete and expect the directory to disappear.
	require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	waitFor(t, 2*time.Second, func() error {
		if _, err := os.Stat(provisioned.Handle); err == nil {
			return errors.New("handle directory still present")
		}
		return nil
	})
	// And the handle must have been inside the configured root — sanity.
	assert.Contains(t, provisioned.Handle, root)
}

func TestVolumeController_RetainsOnDeleteWithRetainPolicy(t *testing.T) {
	ctx, _, ts, _, _ := setupVolumeController(t)
	putStorageClass(t, ts, "sc-3", local.DriverNameLocal)

	vol := &types.Volume{
		ID:               "v-4",
		Name:             "keepme",
		Namespace:        "default",
		StorageClassName: "sc-3",
		AccessMode:       types.AccessModeRWO,
		ReclaimPolicy:    types.ReclaimPolicyRetain,
		Status:           types.VolumeStatusPending,
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusAvailable {
			return errors.New("not yet available")
		}
		return nil
	})
	provisioned := loadVolume(t, ts, vol.Namespace, vol.Name)

	require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))

	// Give the controller a beat to (not) do anything.
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(provisioned.Handle); err != nil {
		t.Fatalf("retain policy must leave handle in place, got: %v", err)
	}
}

// TestVolumeController_SeedsBuiltInStorageClasses verifies that Start
// idempotently creates the built-in "local" (Default:true) and "local-host"
// classes. setupVolumeController already calls Start, so we just inspect
// the store.
func TestVolumeController_SeedsBuiltInStorageClasses(t *testing.T) {
	_, _, ts, _, _ := setupVolumeController(t)

	var localSC types.StorageClass
	require.NoError(t, ts.Get(context.Background(), types.ResourceTypeStorageClass, "", "local", &localSC))
	assert.Equal(t, "local", localSC.Driver)
	assert.True(t, localSC.Default, "built-in 'local' class must be Default:true")
	assert.Equal(t, types.ReclaimPolicyRetain, localSC.ReclaimPolicy)
	assert.Equal(t, "true", localSC.Labels["rune.io/builtin"])

	var hostSC types.StorageClass
	require.NoError(t, ts.Get(context.Background(), types.ResourceTypeStorageClass, "", "local-host", &hostSC))
	assert.Equal(t, "local-host", hostSC.Driver)
	assert.False(t, hostSC.Default, "built-in 'local-host' must not be Default")
}

// TestVolumeController_SeedRespectsExistingClass — if an operator (or a
// previous boot) has already created a class with the same name, the seed
// step must not clobber it.
func TestVolumeController_SeedRespectsExistingClass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()

	// Pre-create a customised "local" class with Default:false. Seeding
	// must leave it alone.
	preExisting := &types.StorageClass{
		ID:            "user-local",
		Name:          "local",
		Driver:        "local",
		ReclaimPolicy: types.ReclaimPolicyDelete,
		Default:       false,
		Labels:        map[string]string{"operator": "owned"},
		CreatedAt:     time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeStorageClass, "", "local", preExisting))

	controller, err := NewController(Options{
		Store:  ts,
		Logger: log.NewLogger(),
	})
	require.NoError(t, err)
	require.NoError(t, controller.Start(ctx))
	t.Cleanup(func() { _ = controller.Stop() })

	var got types.StorageClass
	require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "local", &got))
	assert.Equal(t, "user-local", got.ID, "operator-owned class must not be overwritten")
	assert.False(t, got.Default, "operator-set Default:false must be preserved")
	assert.Equal(t, "owned", got.Labels["operator"])
}

// TestVolumeController_ResolvesDefaultClassWhenUnspecified — a Volume with
// an empty StorageClassName must provision against the seeded Default class.
func TestVolumeController_ResolvesDefaultClassWhenUnspecified(t *testing.T) {
	ctx, _, ts, _, _ := setupVolumeController(t)

	vol := &types.Volume{
		ID:            "v-default",
		Name:          "no-class-specified",
		Namespace:     "default",
		AccessMode:    types.AccessModeRWO,
		ReclaimPolicy: types.ReclaimPolicyRetain,
		Status:        types.VolumeStatusPending,
		// StorageClassName intentionally empty — should resolve to seeded
		// "local" class which is Default:true.
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusAvailable {
			return errors.New("not yet available: " + string(got.Status))
		}
		if got.Handle == "" {
			return errors.New("handle empty")
		}
		return nil
	})
}

// TestVolumeController_DemotesDuplicateDefaultsAtBoot — if multiple
// StorageClasses with Default:true exist before the controller starts
// (e.g. an operator hand-edited two records), the boot enforcement step
// must demote all but one (the most-recently-updated, ties broken by
// name) so the cluster lands in a consistent state.
func TestVolumeController_DemotesDuplicateDefaultsAtBoot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ts := store.NewTestStore()

	// Two pre-existing duplicate Defaults; "newer" is the most-recently-
	// updated of the two. The seed step also creates "local" Default:true
	// at boot, but we override its UpdatedAt below so "newer" wins
	// deterministically. (Without the override, real boot timing makes
	// the freshly-seeded "local" the most recent, which is also valid
	// behaviour — that path is covered by the noop/seed tests already.)
	older := &types.StorageClass{
		ID: "sc-older", Name: "older", Driver: "local",
		Default: true, UpdatedAt: time.Now().Add(-2 * time.Hour),
	}
	newer := &types.StorageClass{
		ID: "sc-newer", Name: "newer", Driver: "local",
		Default: true, UpdatedAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeStorageClass, "", older.Name, older))
	require.NoError(t, ts.Create(ctx, types.ResourceTypeStorageClass, "", newer.Name, newer))

	controller, err := NewController(Options{
		Store:  ts,
		Logger: log.NewLogger(),
	})
	require.NoError(t, err)
	require.NoError(t, controller.Start(ctx))
	t.Cleanup(func() { _ = controller.Stop() })

	// After boot, only "newer" (UpdatedAt = now+1h) should still be
	// Default. "older" must be demoted, and the seeded "local" (which
	// landed Default:true at boot) must also be demoted because "newer"
	// is the most-recently-updated.
	waitFor(t, 2*time.Second, func() error {
		var n, o, l types.StorageClass
		require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "newer", &n))
		require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "older", &o))
		require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "local", &l))
		if !n.Default {
			return errors.New("newer should still be Default")
		}
		if o.Default {
			return errors.New("older should be demoted")
		}
		if l.Default {
			return errors.New("seeded 'local' should be demoted")
		}
		return nil
	})
}

// TestVolumeController_DemotesPreviousDefaultOnNewWrite — when an
// operator creates or updates a StorageClass with Default:true, the
// previously-default class must be flipped to false atomically so the
// invariant holds at all times.
func TestVolumeController_DemotesPreviousDefaultOnNewWrite(t *testing.T) {
	ctx, _, ts, _, _ := setupVolumeController(t)

	// Boot completes with seeded "local" as Default. Now the operator
	// creates a new class also marked Default:true. The watch should
	// catch it and demote "local".
	newDefault := &types.StorageClass{
		ID:        "sc-cloud",
		Name:      "do-block-ssd",
		Driver:    "local",
		Default:   true,
		UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeStorageClass, "", newDefault.Name, newDefault))

	waitFor(t, 2*time.Second, func() error {
		var localSC types.StorageClass
		require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "local", &localSC))
		if localSC.Default {
			return errors.New("'local' should have been demoted")
		}
		var cloud types.StorageClass
		require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "do-block-ssd", &cloud))
		if !cloud.Default {
			return errors.New("'do-block-ssd' should still be Default")
		}
		return nil
	})
}

// TestVolumeController_NonDefaultWriteIsNoop — writes to non-Default
// classes must not trigger any demotion.
func TestVolumeController_NonDefaultWriteIsNoop(t *testing.T) {
	ctx, _, ts, _, _ := setupVolumeController(t)

	notDefault := &types.StorageClass{
		ID: "sc-x", Name: "x", Driver: "local",
		Default:   false,
		UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeStorageClass, "", notDefault.Name, notDefault))

	// Give the watch a moment to (not) act.
	time.Sleep(150 * time.Millisecond)

	var localSC types.StorageClass
	require.NoError(t, ts.Get(ctx, types.ResourceTypeStorageClass, "", "local", &localSC))
	assert.True(t, localSC.Default, "seeded 'local' must remain Default when a non-Default class is written")
}

// startKnobController boots a controller with the given typed-knob
// overrides and tears it down on test cleanup. Mirrors
// setupVolumeController but lets the test set DefaultStorageClass and
// PreserveOnDelete.
func startKnobController(t *testing.T, defaultSC *string, preserve bool) (context.Context, *store.TestStore, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ts := store.NewTestStore()
	root := t.TempDir()

	controller, err := NewController(Options{
		Store:  ts,
		Logger: log.NewLogger(),
		DriverConfigs: map[string]map[string]any{
			local.DriverNameLocal: {"localVolumeRoot": root},
		},
		DefaultStorageClass: defaultSC,
		PreserveOnDelete:    preserve,
	})
	require.NoError(t, err)
	require.NoError(t, controller.Start(ctx))

	t.Cleanup(func() {
		_ = controller.Stop()
		cancel()
	})
	return ctx, ts, root
}

// TestVolumeController_DefaultStorageClassOverridePromotesNamed —
// runefile [storage].defaultStorageClass set to a non-built-in name
// promotes that class to Default:true at boot and demotes the seeded
// "local" class.
func TestVolumeController_DefaultStorageClassOverridePromotesNamed(t *testing.T) {
	// Pre-seed the named class into the store BEFORE Start so the
	// override path has something to promote.
	ts := store.NewTestStore()
	root := t.TempDir()
	custom := &types.StorageClass{
		ID: "sc-custom", Name: "custom", Driver: local.DriverNameLocal,
		Default:   false,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, ts.Create(context.Background(), types.ResourceTypeStorageClass, "", custom.Name, custom))

	target := "custom"
	ctrl, err := NewController(Options{
		Store:  ts,
		Logger: log.NewLogger(),
		DriverConfigs: map[string]map[string]any{
			local.DriverNameLocal: {"localVolumeRoot": root},
		},
		DefaultStorageClass: &target,
	})
	require.NoError(t, err)
	bgCtx, cancel := context.WithCancel(context.Background())
	require.NoError(t, ctrl.Start(bgCtx))
	t.Cleanup(func() { _ = ctrl.Stop(); cancel() })

	waitFor(t, 2*time.Second, func() error {
		var sc types.StorageClass
		if err := ts.Get(bgCtx, types.ResourceTypeStorageClass, "", "custom", &sc); err != nil {
			return err
		}
		if !sc.Default {
			return errors.New("custom not yet Default")
		}
		var localSC types.StorageClass
		if err := ts.Get(bgCtx, types.ResourceTypeStorageClass, "", "local", &localSC); err != nil {
			return err
		}
		if localSC.Default {
			return errors.New("local still Default")
		}
		return nil
	})
}

// TestVolumeController_DefaultStorageClassEmptyDemotesAll —
// `defaultStorageClass: ""` in the runefile clears every Default flag
// at boot.
func TestVolumeController_DefaultStorageClassEmptyDemotesAll(t *testing.T) {
	empty := ""
	ctx, ts, _ := startKnobController(t, &empty, false)

	waitFor(t, 2*time.Second, func() error {
		var all []types.StorageClass
		if err := ts.List(ctx, types.ResourceTypeStorageClass, "", &all); err != nil {
			return err
		}
		for i := range all {
			if all[i].Default {
				return errors.New("class still Default: " + all[i].Name)
			}
		}
		return nil
	})
}

// TestVolumeController_PreserveOnDeleteSkipsLocalDriverDelete — when
// preserveOnDelete is set and a local-driver Volume is deleted, the
// reclaimer must NOT remove the on-disk handle even though the
// reclaim policy is Delete.
func TestVolumeController_PreserveOnDeleteSkipsLocalDriverDelete(t *testing.T) {
	ctx, ts, _ := startKnobController(t, nil, true)
	putStorageClass(t, ts, "sc-preserve", local.DriverNameLocal)

	vol := &types.Volume{
		ID:               "v-preserve",
		Name:             "keepme",
		Namespace:        "default",
		StorageClassName: "sc-preserve",
		AccessMode:       types.AccessModeRWO,
		ReclaimPolicy:    types.ReclaimPolicyDelete,
		Status:           types.VolumeStatusPending,
		CreatedAt:        time.Now().UTC(),
	}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))

	waitFor(t, 2*time.Second, func() error {
		got := loadVolume(t, ts, vol.Namespace, vol.Name)
		if got.Status != types.VolumeStatusAvailable {
			return errors.New("not yet available")
		}
		return nil
	})
	provisioned := loadVolume(t, ts, vol.Namespace, vol.Name)
	require.NotEmpty(t, provisioned.Handle)

	// Delete the volume row and assert the handle directory survives.
	require.NoError(t, ts.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	// Give the reconcile loop time to (not) reclaim.
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(provisioned.Handle); err != nil {
		t.Fatalf("handle directory was reclaimed despite preserveOnDelete=true: %v", err)
	}
}

// newBadgerVolumeController runs the controller on a real Badger store,
// which is what production uses and the only store whose delete events
// carry an untyped body.
func newBadgerVolumeController(t *testing.T, reclaimEvery time.Duration) (context.Context, *store.BadgerStore) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bs := store.NewBadgerStore(log.NewLogger())
	require.NoError(t, bs.Open(t.TempDir()))
	t.Cleanup(func() { _ = bs.Close() })
	controller, err := NewController(Options{
		Store:                bs,
		Logger:               log.NewLogger(),
		DriverConfigs:        map[string]map[string]any{local.DriverNameLocal: {"localVolumeRoot": t.TempDir()}},
		ReclaimRetryInterval: reclaimEvery,
	})
	require.NoError(t, err)
	require.NoError(t, controller.Start(ctx))
	t.Cleanup(func() { _ = controller.Stop() })
	class := &types.StorageClass{ID: "sc-b", Name: "sc-b", Driver: local.DriverNameLocal, CreatedAt: time.Now().UTC()}
	require.NoError(t, bs.Create(ctx, types.ResourceTypeStorageClass, "", class.Name, class))
	return ctx, bs
}

func provisionDeletePolicyVolume(t *testing.T, ctx context.Context, bs *store.BadgerStore, name string) types.Volume {
	t.Helper()
	vol := &types.Volume{
		ID: "v-" + name, Name: name, Namespace: "default", StorageClassName: "sc-b",
		AccessMode: types.AccessModeRWO, ReclaimPolicy: types.ReclaimPolicyDelete, Status: types.VolumeStatusPending,
	}
	require.NoError(t, bs.Create(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, vol))
	var got types.Volume
	waitFor(t, 3*time.Second, func() error {
		if err := bs.Get(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name, &got); err != nil {
			return err
		}
		if got.Status != types.VolumeStatusAvailable || got.Handle == "" {
			return errors.New("not yet available")
		}
		return nil
	})
	return got
}

func gone(path string) func() error {
	return func() error {
		if _, err := os.Stat(path); err == nil {
			return errors.New("backing directory still present")
		}
		return nil
	}
}

// Production runs on the Badger store, which emits a deleted row as an
// untyped map. Reclaim must still run; the test store's typed bodies hid
// that it did not.
func TestVolumeController_ReclaimsOnDeleteWithBadgerStore(t *testing.T) {
	ctx, bs := newBadgerVolumeController(t, 0)
	vol := provisionDeletePolicyVolume(t, ctx, bs, "ephemeral")
	require.NoError(t, bs.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	waitFor(t, 3*time.Second, gone(vol.Handle))
}

// A volume row can be deleted while an instance still mounts it. Its
// storage must survive until that instance is gone, then be reclaimed.
func TestVolumeController_DefersReclaimWhileInUse(t *testing.T) {
	ctx, bs := newBadgerVolumeController(t, 50*time.Millisecond)
	vol := provisionDeletePolicyVolume(t, ctx, bs, "busy")
	inst := &types.Instance{
		ID: "i-1", Name: "api-0", Namespace: "default", ServiceID: "svc", ServiceName: "api",
		Status: types.InstanceStatusRunning,
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
			{Name: "data", MountPath: "/data", Source: vol.Handle, VolumeName: vol.Name},
		}},
	}
	require.NoError(t, bs.Create(ctx, types.ResourceTypeInstance, inst.Namespace, inst.Name, inst))

	require.NoError(t, bs.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(vol.Handle)
	require.NoError(t, err, "storage must survive while an instance mounts it")

	inst.Status = types.InstanceStatusDeleted
	require.NoError(t, bs.Update(ctx, types.ResourceTypeInstance, inst.Namespace, inst.Name, inst))
	waitFor(t, 3*time.Second, gone(vol.Handle))
}

// A deferred reclaim whose volume comes back (same name and handle) must
// not delete the storage it now uses.
func TestVolumeController_DeferredReclaimDroppedWhenVolumeReturns(t *testing.T) {
	ctx, bs := newBadgerVolumeController(t, 50*time.Millisecond)
	vol := provisionDeletePolicyVolume(t, ctx, bs, "back")
	inst := &types.Instance{
		ID: "i-2", Name: "api-1", Namespace: "default", ServiceID: "svc", ServiceName: "api",
		Status:   types.InstanceStatusRunning,
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{{Name: "data", MountPath: "/data", VolumeName: vol.Name}}},
	}
	require.NoError(t, bs.Create(ctx, types.ResourceTypeInstance, inst.Namespace, inst.Name, inst))
	require.NoError(t, bs.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	time.Sleep(150 * time.Millisecond)

	// The volume returns with its storage, then the old user goes away.
	back := vol
	require.NoError(t, bs.Create(ctx, types.ResourceTypeVolume, back.Namespace, back.Name, &back))
	time.Sleep(150 * time.Millisecond)
	inst.Status = types.InstanceStatusDeleted
	require.NoError(t, bs.Update(ctx, types.ResourceTypeInstance, inst.Namespace, inst.Name, inst))
	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(vol.Handle)
	assert.NoError(t, err, "a returned volume's storage must not be reclaimed")
}

func TestDeletedVolume(t *testing.T) {
	v, err := deletedVolume(map[string]interface{}{"name": "data", "namespace": "prod", "handle": "h", "reclaimPolicy": "delete"})
	require.NoError(t, err)
	assert.Equal(t, "h", v.Handle)
	assert.Equal(t, types.ReclaimPolicyDelete, v.ReclaimPolicy)
	_, err = deletedVolume(nil)
	assert.Error(t, err)
	typed := &types.Volume{Name: "x"}
	got, err := deletedVolume(typed)
	require.NoError(t, err)
	assert.Same(t, typed, got)
}

// An instance in another namespace that claims this volume (claim
// "default/<name>") still holds it.
func TestVolumeController_DefersReclaimForCrossNamespaceClaim(t *testing.T) {
	ctx, bs := newBadgerVolumeController(t, 50*time.Millisecond)
	vol := provisionDeletePolicyVolume(t, ctx, bs, "shared")
	inst := &types.Instance{
		ID: "i-x", Name: "web-0", Namespace: "web", ServiceID: "svc", ServiceName: "web",
		Status: types.InstanceStatusRunning,
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
			{Name: "data", MountPath: "/data", VolumeName: vol.Name, VolumeNamespace: "default"},
		}},
	}
	require.NoError(t, bs.Create(ctx, types.ResourceTypeInstance, inst.Namespace, inst.Name, inst))
	require.NoError(t, bs.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(vol.Handle)
	require.NoError(t, err, "a cross-namespace claim still holds the volume")
}

// A volume of the same name in another namespace is a different volume:
// its users must not hold this one's reclaim.
func TestVolumeController_SameNameOtherNamespaceDoesNotDefer(t *testing.T) {
	ctx, bs := newBadgerVolumeController(t, 50*time.Millisecond)
	vol := provisionDeletePolicyVolume(t, ctx, bs, "data")
	inst := &types.Instance{
		ID: "i-o", Name: "api-0", Namespace: "other", ServiceID: "svc", ServiceName: "api",
		Status: types.InstanceStatusRunning,
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
			{Name: "data", MountPath: "/data", VolumeName: vol.Name},
		}},
	}
	require.NoError(t, bs.Create(ctx, types.ResourceTypeInstance, inst.Namespace, inst.Name, inst))
	require.NoError(t, bs.Delete(ctx, types.ResourceTypeVolume, vol.Namespace, vol.Name))
	waitFor(t, 3*time.Second, gone(vol.Handle))
}

// A deferral that never clears is reported again, but not on every tick.
func TestWarnStillWaitingCadence(t *testing.T) {
	c := &volumeController{logger: log.NewLogger()}
	p := &pendingReclaim{vol: &types.Volume{Name: "v", Namespace: "default"}, since: time.Now(), lastWarn: time.Now()}
	first := p.lastWarn
	c.warnStillWaiting(p, []string{"default/api-0"})
	assert.Equal(t, first, p.lastWarn, "not due yet: no warning")
	p.lastWarn = time.Now().Add(-reclaimWaitWarnEvery - time.Second)
	c.warnStillWaiting(p, []string{"default/api-0"})
	assert.WithinDuration(t, time.Now(), p.lastWarn, time.Second, "due: warned and re-armed")
}

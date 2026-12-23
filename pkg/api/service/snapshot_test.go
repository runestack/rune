package service

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newSnapshotTestServices(t *testing.T) (*SnapshotService, *VolumeService, store.Store) {
	t.Helper()
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	return NewSnapshotService(st, log.GetDefaultLogger()),
		NewVolumeService(st, log.GetDefaultLogger()),
		st
}

// seedVolume writes a Volume row directly through the repo so the
// snapshot service has a source to look up.
func seedVolume(t *testing.T, st store.Store, ns, name string) {
	t.Helper()
	repo := repos.NewVolumeRepo(st)
	v := &types.Volume{
		Name:             name,
		Namespace:        ns,
		StorageClassName: "local",
		Size:             "1Gi",
		AccessMode:       types.AccessModeRWO,
		Status:           types.VolumeStatusAvailable,
		Handle:           "h-" + name,
	}
	if err := repo.Create(context.Background(), v); err != nil {
		t.Fatalf("seed volume: %v", err)
	}
}

func TestSnapshotServiceCRUD(t *testing.T) {
	ctx := context.Background()
	svc, _, st := newSnapshotTestServices(t)
	seedVolume(t, st, "prod", "data")

	resp, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot: &generated.Snapshot{
			Name:         "snap1",
			Namespace:    "prod",
			SourceVolume: "data",
		},
		EnsureNamespace: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if resp.Snapshot.Phase != string(types.SnapshotPhasePending) {
		t.Fatalf("phase: want Pending, got %q", resp.Snapshot.Phase)
	}

	getResp, err := svc.GetSnapshot(ctx, &generated.GetSnapshotRequest{Name: "snap1", Namespace: "prod"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if getResp.Snapshot.SourceVolume != "data" {
		t.Fatalf("source: %s", getResp.Snapshot.SourceVolume)
	}

	listResp, err := svc.ListSnapshots(ctx, &generated.ListSnapshotsRequest{Namespace: "prod"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listResp.Snapshots) != 1 {
		t.Fatalf("list: want 1, got %d", len(listResp.Snapshots))
	}
}

func TestSnapshotServiceCreateMissingSource(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newSnapshotTestServices(t)
	_, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot: &generated.Snapshot{
			Name:         "orphan",
			Namespace:    "prod",
			SourceVolume: "ghost",
		},
		EnsureNamespace: true,
	})
	if err == nil {
		t.Fatalf("expected FailedPrecondition for missing source volume")
	}
}

func TestSnapshotServiceDeleteTwoPhase(t *testing.T) {
	ctx := context.Background()
	svc, _, st := newSnapshotTestServices(t)
	seedVolume(t, st, "prod", "data")

	if _, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot: &generated.Snapshot{
			Name:         "snap1",
			Namespace:    "prod",
			SourceVolume: "data",
		},
		EnsureNamespace: true,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	repo := repos.NewSnapshotRepo(st)
	for _, tc := range []struct {
		phase  types.SnapshotPhase
		handle string
	}{
		{types.SnapshotPhasePending, ""},
		{types.SnapshotPhaseCreating, ""},
		{types.SnapshotPhaseReady, "/tmp/snap1"},
		{types.SnapshotPhaseFailed, ""}, // can have files on disk
		{types.SnapshotPhaseFailed, "/tmp/snap1"},
		{types.SnapshotPhaseDeleting, "/tmp/snap1"},
	} {
		cur, err := repo.Get(ctx, "prod", "snap1")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		cur.Phase, cur.Handle, cur.Driver, cur.Reason, cur.Message = tc.phase, tc.handle, "local", "Old", "old"
		if err := repo.Update(ctx, cur); err != nil {
			t.Fatalf("update: %v", err)
		}
		if _, err := svc.DeleteSnapshot(ctx, &generated.DeleteSnapshotRequest{Name: "snap1", Namespace: "prod"}); err != nil {
			t.Fatalf("delete: %v", err)
		}
		// The controller removes the row.
		got, err := repo.Get(ctx, "prod", "snap1")
		if err != nil {
			t.Fatalf("%s: get after delete: %v", tc.phase, err)
		}
		if got.Phase != types.SnapshotPhaseDeleting || got.Handle != tc.handle || got.Reason != "" || got.Message != "" {
			t.Fatalf("%s: got %+v", tc.phase, got)
		}
	}
	_, err := svc.DeleteSnapshot(ctx, &generated.DeleteSnapshotRequest{Name: "ghost", Namespace: "prod"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("missing snapshot: %v", err)
	}
}

func TestSnapshotServiceRestoreVolume(t *testing.T) {
	ctx := context.Background()
	svc, vsvc, st := newSnapshotTestServices(t)
	seedVolume(t, st, "prod", "data")

	// Create + promote snapshot to Ready.
	if _, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot: &generated.Snapshot{
			Name:         "snap1",
			Namespace:    "prod",
			SourceVolume: "data",
		},
		EnsureNamespace: true,
	}); err != nil {
		t.Fatalf("create snap: %v", err)
	}
	repo := repos.NewSnapshotRepo(st)
	cur, err := repo.Get(ctx, "prod", "snap1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	cur.Phase = types.SnapshotPhaseReady
	cur.Handle = "/tmp/snap1"
	cur.Driver = "local"
	if err := repo.Update(ctx, cur); err != nil {
		t.Fatalf("promote: %v", err)
	}

	// The source being kept on purpose says nothing about the new volume.
	var src types.Volume
	if err := st.UpdateFunc(ctx, types.ResourceTypeVolume, "prod", "data", &src, func() error {
		src.ReclaimPolicy = types.ReclaimPolicyDelete
		src.Keep(time.Now())
		return nil
	}); err != nil {
		t.Fatalf("keep the source: %v", err)
	}

	resp, err := svc.RestoreVolume(ctx, &generated.RestoreVolumeRequest{
		SnapshotName:      "snap1",
		SnapshotNamespace: "prod",
		TargetVolumeName:  "data-restored",
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if resp.Volume.ReclaimPolicy != "delete" || resp.Volume.Kept != nil {
		t.Fatalf("the new volume took the source's mark: %v", resp.Volume)
	}
	if resp.Volume.Name != "data-restored" {
		t.Fatalf("target name: %s", resp.Volume.Name)
	}
	// The restore stamp must be on the target volume.
	got, err := vsvc.GetVolume(ctx, &generated.GetVolumeRequest{Name: "data-restored", Namespace: "prod"})
	if err != nil {
		t.Fatalf("get target: %v", err)
	}
	stamp := got.Volume.Parameters[types.RestoreFromSnapshotParam]
	if stamp != "prod/snap1" {
		t.Fatalf("restore stamp: want %q, got %q", "prod/snap1", stamp)
	}
}

func TestSnapshotServiceRestoreNotReady(t *testing.T) {
	ctx := context.Background()
	svc, _, st := newSnapshotTestServices(t)
	seedVolume(t, st, "prod", "data")
	if _, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot: &generated.Snapshot{
			Name:         "snap1",
			Namespace:    "prod",
			SourceVolume: "data",
		},
		EnsureNamespace: true,
	}); err != nil {
		t.Fatalf("create snap: %v", err)
	}
	// Snapshot is still Pending; restore must fail.
	if _, err := svc.RestoreVolume(ctx, &generated.RestoreVolumeRequest{
		SnapshotName:      "snap1",
		SnapshotNamespace: "prod",
		TargetVolumeName:  "data-restored",
	}); err == nil {
		t.Fatalf("expected restore to fail when snapshot not Ready")
	}
}

// Restoring another namespace's snapshot into your own copies its data, so
// it needs snapshots:reveal in the snapshot's namespace.
func TestSnapshotServiceRestoreVolume_CrossNamespaceNeedsReveal(t *testing.T) {
	ctx := context.Background()
	svc, _, st := newSnapshotTestServices(t)
	seedVolume(t, st, "prod", "data")
	if _, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot:        &generated.Snapshot{Name: "snap1", Namespace: "prod", SourceVolume: "data"},
		EnsureNamespace: true,
	}); err != nil {
		t.Fatalf("create snap: %v", err)
	}
	repo := repos.NewSnapshotRepo(st)
	cur, err := repo.Get(ctx, "prod", "snap1")
	if err != nil {
		t.Fatal(err)
	}
	cur.Phase = types.SnapshotPhaseReady
	if err := repo.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}

	if err := repos.NewNamespaceRepo(st).Create(ctx, &types.Namespace{Name: "trial"}); err != nil {
		t.Fatal(err)
	}
	svc.SetAdmission(authz.NewGate(denyAuth{}))
	_, err = svc.RestoreVolume(authctx.WithSubject(ctx, "ci"), &generated.RestoreVolumeRequest{
		SnapshotName:      "snap1",
		SnapshotNamespace: "prod",
		TargetVolumeName:  "stolen",
		TargetNamespace:   "trial",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("want PermissionDenied, got %v", err)
	}
}

// CreateSnapshot must ignore a client's Handle/Phase/Driver: Handle and Phase
// are the escape (a Ready snapshot with a chosen Handle is read at restore),
// and Driver must come from the source volume's class.
func TestSnapshotService_CreateClearsClientControlledFields(t *testing.T) {
	ctx := context.Background()
	svc, _, st := newSnapshotTestServices(t)
	if err := repos.NewStorageClassRepo(st).Create(ctx, &types.StorageClass{Name: "local", Driver: "local"}); err != nil {
		t.Fatal(err)
	}
	seedVolume(t, st, "prod", "data")

	resp, err := svc.CreateSnapshot(ctx, &generated.CreateSnapshotRequest{
		Snapshot: &generated.Snapshot{
			Name: "snap1", Namespace: "prod", SourceVolume: "data",
			Handle: "/etc", Phase: string(types.SnapshotPhaseReady), Driver: "evil", Id: "client-id",
		},
		EnsureNamespace: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if resp.Snapshot.Handle != "" {
		t.Errorf("client Handle survived: %q", resp.Snapshot.Handle)
	}
	if resp.Snapshot.Phase == string(types.SnapshotPhaseReady) {
		t.Errorf("client Phase=Ready survived: %q", resp.Snapshot.Phase)
	}
	if resp.Snapshot.Driver != "local" {
		t.Errorf("Driver = %q, want derived \"local\"", resp.Snapshot.Driver)
	}
	stored, err := svc.repo.Get(ctx, "prod", "snap1")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Handle != "" || stored.Phase == types.SnapshotPhaseReady || stored.Driver != "local" || stored.ID == "client-id" {
		t.Fatalf("control fields stored from client: %+v", stored)
	}
}

func TestDeleteSnapshot_AbandonStorage(t *testing.T) {
	ctx := context.Background()
	svc, _, st := newSnapshotTestServices(t)
	repo := repos.NewSnapshotRepo(st)
	req := &generated.DeleteSnapshotRequest{Name: "nightly", Namespace: "prod", AbandonStorage: true}
	for _, phase := range []types.SnapshotPhase{types.SnapshotPhaseFailed, types.SnapshotPhaseDeleting, types.SnapshotPhaseReady} {
		require.NoError(t, repo.Create(ctx, &types.Snapshot{Name: "nightly", Namespace: "prod", SourceVolume: "data", Handle: "snap-1", Phase: phase}))
		got, err := svc.GetSnapshot(ctx, &generated.GetSnapshotRequest{Name: "nightly", Namespace: "prod"})
		require.NoError(t, err)
		require.True(t, got.CanAbandonStorage)
		_, err = svc.DeleteSnapshot(ctx, req)
		require.NoError(t, err)
		_, err = repo.Get(ctx, "prod", "nightly")
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	_, err := svc.DeleteSnapshot(ctx, req)
	require.Equal(t, codes.NotFound, status.Code(err))
}

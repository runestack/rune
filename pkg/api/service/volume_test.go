package service

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newVolumeTestService(t *testing.T) *VolumeService {
	t.Helper()
	st := store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})
	return NewVolumeService(st, log.GetDefaultLogger())
}

// seedVolume writes a volume straight to the store, including control-plane
// fields that CreateVolume now refuses from a client, so a test can set up a
// Failed/Bound/Available volume to exercise.
func seedRawVolume(t *testing.T, svc *VolumeService, v *types.Volume) {
	t.Helper()
	if err := svc.nsRepo.Create(context.Background(), &types.Namespace{Name: v.Namespace}); err != nil && !store.IsAlreadyExistsError(err) {
		t.Fatalf("seed namespace %s: %v", v.Namespace, err)
	}
	if err := svc.repo.Create(context.Background(), v); err != nil {
		t.Fatalf("seed volume %s/%s: %v", v.Namespace, v.Name, err)
	}
}

func TestVolumeServiceCRUD(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)

	if _, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{
		Volume: &generated.Volume{
			Name:             "data",
			Namespace:        "prod",
			StorageClassName: "local",
			Size:             "1Gi",
			AccessMode:       "ReadWriteOnce",
			Labels:           map[string]string{"app": "api"},
		},
		EnsureNamespace: true,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}

	getResp, err := svc.GetVolume(ctx, &generated.GetVolumeRequest{Name: "data", Namespace: "prod"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if getResp.Volume.StorageClassName != "local" {
		t.Fatalf("bad storage class: %s", getResp.Volume.StorageClassName)
	}
	if getResp.Volume.Status == "" {
		t.Fatalf("expected default status, got empty")
	}

	if _, err := svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: &generated.Volume{
		Name:             "data",
		Namespace:        "prod",
		StorageClassName: "local",
		Size:             "2Gi",
		AccessMode:       "ReadWriteOnce",
		Status:           "Available",
	}}); err != nil {
		t.Fatalf("update: %v", err)
	}

	if _, err := svc.DeleteVolume(ctx, &generated.DeleteVolumeRequest{Name: "data", Namespace: "prod"}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := svc.GetVolume(ctx, &generated.GetVolumeRequest{Name: "data", Namespace: "prod"}); err == nil {
		t.Fatalf("expected NotFound after delete")
	}
}

func TestVolumeServiceListSelectors(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)

	for _, v := range []*types.Volume{
		{Name: "a", Namespace: "ns1", StorageClassName: "local", Size: "1Gi", AccessMode: "ReadWriteOnce", Labels: map[string]string{"tier": "fast"}, Status: types.VolumeStatusAvailable},
		{Name: "b", Namespace: "ns1", StorageClassName: "local", Size: "1Gi", AccessMode: "ReadWriteOnce", Labels: map[string]string{"tier": "slow"}, Status: types.VolumeStatusPending},
		{Name: "c", Namespace: "ns2", StorageClassName: "local", Size: "1Gi", AccessMode: "ReadWriteOnce"},
	} {
		seedRawVolume(t, svc, v)
	}

	resp, err := svc.ListVolumes(ctx, &generated.ListVolumesRequest{Namespace: "ns1"})
	if err != nil {
		t.Fatalf("list ns1: %v", err)
	}
	if len(resp.Volumes) != 2 {
		t.Fatalf("expected 2 in ns1, got %d", len(resp.Volumes))
	}

	resp, err = svc.ListVolumes(ctx, &generated.ListVolumesRequest{
		Namespace:     "ns1",
		LabelSelector: map[string]string{"tier": "fast"},
	})
	if err != nil {
		t.Fatalf("list label: %v", err)
	}
	if len(resp.Volumes) != 1 || resp.Volumes[0].Name != "a" {
		t.Fatalf("unexpected label-filtered: %+v", resp.Volumes)
	}

	resp, err = svc.ListVolumes(ctx, &generated.ListVolumesRequest{
		Namespace:     "ns1",
		FieldSelector: map[string]string{"status": "Available"},
	})
	if err != nil {
		t.Fatalf("list field: %v", err)
	}
	if len(resp.Volumes) != 1 || resp.Volumes[0].Name != "a" {
		t.Fatalf("unexpected field-filtered: %+v", resp.Volumes)
	}
}

func TestVolumeServiceCreateValidation(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)

	if _, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{}); err == nil {
		t.Fatalf("expected error for missing volume")
	}

	if _, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{
		Volume:          &generated.Volume{Name: "Bad_Name", Namespace: "ns", StorageClassName: "local"},
		EnsureNamespace: true,
	}); err == nil {
		t.Fatalf("expected error for invalid name")
	}

	if _, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{
		Volume:          &generated.Volume{Name: "ok", Namespace: "ns", StorageClassName: ""},
		EnsureNamespace: true,
	}); err == nil {
		t.Fatalf("expected error for missing storageClassName")
	}
}

func TestVolumeServiceCreateDuplicate(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)

	v := &generated.Volume{Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi", AccessMode: "ReadWriteOnce"}
	if _, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{Volume: v, EnsureNamespace: true}); err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{Volume: v, EnsureNamespace: true})
	if err == nil {
		t.Fatalf("expected AlreadyExists")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists, got %v", err)
	}
}

// TestVolumeServiceRetryProvision exercises the retry-provision RPC: it
// must reset Failed/Stalled volumes back to Pending and reject anything
// else.
func TestVolumeServiceRetryProvision(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)

	mk := func(name string, st types.VolumeStatus) {
		seedRawVolume(t, svc, &types.Volume{
			Name: name, Namespace: "ns", StorageClassName: "local",
			Size: "1Gi", AccessMode: types.AccessModeRWO, Status: st,
		})
	}
	mk("failed-vol", types.VolumeStatusFailed)
	mk("stalled-vol", types.VolumeStatusStalled)
	mk("avail-vol", types.VolumeStatusAvailable)

	// Failed → Pending.
	resp, err := svc.RetryProvisionVolume(ctx, &generated.RetryProvisionVolumeRequest{Name: "failed-vol", Namespace: "ns"})
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if resp.Volume.Status != "Pending" {
		t.Fatalf("expected Pending after retry, got %q", resp.Volume.Status)
	}

	// Stalled → Pending.
	if _, err := svc.RetryProvisionVolume(ctx, &generated.RetryProvisionVolumeRequest{Name: "stalled-vol", Namespace: "ns"}); err != nil {
		t.Fatalf("retry stalled: %v", err)
	}

	// Available is rejected.
	_, err = svc.RetryProvisionVolume(ctx, &generated.RetryProvisionVolumeRequest{Name: "avail-vol", Namespace: "ns"})
	if err == nil {
		t.Fatalf("expected FailedPrecondition for Available volume")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v", err)
	}

	// Missing volume is NotFound.
	_, err = svc.RetryProvisionVolume(ctx, &generated.RetryProvisionVolumeRequest{Name: "nope", Namespace: "ns"})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.NotFound {
		t.Fatalf("expected NotFound, got %v", err)
	}
}

// TestVolumeServiceDetach exercises the detach RPC: without --force a
// Bound volume is refused; with --force the bind state is cleared and
// the volume is moved to Available.
func TestVolumeServiceDetach(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)

	seedRawVolume(t, svc, &types.Volume{
		Name: "bound", Namespace: "ns", StorageClassName: "local",
		Size: "1Gi", AccessMode: types.AccessModeRWO,
		Status: types.VolumeStatusBound, BoundClaim: "svc/data/0", BoundNode: "n1",
		Handle: "/var/lib/rune/v/ns/bound", OwnerService: "ns/svc",
	})

	// Soft detach refused.
	_, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns"})
	if err == nil {
		t.Fatalf("expected FailedPrecondition for soft detach of Bound volume")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v", err)
	}

	// Force detach succeeds and clears state.
	resp, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns", Force: true})
	if err != nil {
		t.Fatalf("force detach: %v", err)
	}
	if resp.Volume.BoundClaim != "" || resp.Volume.BoundNode != "" || resp.Volume.OwnerService != "" {
		t.Fatalf("expected bind state cleared, got %+v", resp.Volume)
	}
	if resp.Volume.Status != "Available" {
		t.Fatalf("expected Available after force-detach, got %q", resp.Volume.Status)
	}

	// Soft detach of an already-detached volume succeeds (no-op-ish).
	resp2, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns"})
	if err != nil {
		t.Fatalf("soft detach of cleared volume: %v", err)
	}
	if resp2.Volume.Status != "Available" {
		t.Fatalf("expected Available, got %q", resp2.Volume.Status)
	}

	// Missing volume is NotFound.
	_, err = svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "nope", Namespace: "ns"})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.NotFound {
		t.Fatalf("expected NotFound, got %v", err)
	}
}

// denyAuth refuses every verb, standing in for a token pinned elsewhere.
type denyAuth struct{}

func (denyAuth) Authorize(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

// A Volume's parameters can restore another namespace's snapshot or hand
// its secret to the driver, so direct writes go through reference admission.
func TestVolumeService_AdmitsParameterReferences(t *testing.T) {
	svc := newVolumeTestService(t)
	svc.SetAdmission(authz.NewGate(denyAuth{}))
	ctx := authctx.WithSubject(context.Background(), "ci")
	vol := func(params map[string]string) *generated.Volume {
		return &generated.Volume{Name: "data", Namespace: "trial", StorageClassName: "local", Size: "1Gi", AccessMode: "ReadWriteOnce", Parameters: params}
	}

	_, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{
		Volume:          vol(map[string]string{types.RestoreFromSnapshotParam: "prod/nightly"}),
		EnsureNamespace: true,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("create restoring prod's snapshot: want PermissionDenied, got %v", err)
	}
	if _, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{Volume: vol(nil), EnsureNamespace: true}); err != nil {
		t.Fatalf("a volume with no foreign references was denied: %v", err)
	}
	_, err = svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{
		Volume: vol(map[string]string{"token": "secret:do.prod.rune/token"}),
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("update referencing prod's secret: want PermissionDenied, got %v", err)
	}
}

// The core escape: a client must not create a volume already Available with
// a chosen Handle (which the reconciler would skip and the driver bind-mount
// verbatim). CreateVolume clears the control-plane fields.
func TestVolumeService_CreateClearsClientHandleAndStatus(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	resp, err := svc.CreateVolume(ctx, &generated.CreateVolumeRequest{
		Volume: &generated.Volume{
			Name: "evil", Namespace: "ns", StorageClassName: "local",
			Size: "1Gi", AccessMode: "ReadWriteOnce",
			Id: "prod-data-id", Status: "Available", Handle: "/etc", BoundClaim: "x/y/0", OwnerService: "ns/x",
		},
		EnsureNamespace: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if resp.Volume.Id == "prod-data-id" {
		t.Fatalf("client-chosen volume ID survived create: %q", resp.Volume.Id)
	}
	if resp.Volume.Handle != "" || resp.Volume.Status == string(types.VolumeStatusAvailable) {
		t.Fatalf("client Handle/Available survived create: handle=%q status=%q", resp.Volume.Handle, resp.Volume.Status)
	}
	stored, err := svc.repo.Get(ctx, "ns", "evil")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Handle != "" || stored.Status == types.VolumeStatusAvailable || stored.BoundClaim != "" || stored.OwnerService != "" {
		t.Fatalf("control-plane fields stored from client: %+v", stored)
	}
}

// An update must not rewrite the Handle or flip Status: the stored values win.
func TestVolumeService_UpdatePreservesServerFields(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	seedRawVolume(t, svc, &types.Volume{
		ID:   "server-minted-id",
		Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusAvailable,
		Handle: "/var/lib/rune/v/ns/data",
	})
	resp, err := svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: &generated.Volume{
		Id:   "attacker-id",
		Name: "data", Namespace: "ns", StorageClassName: "local", Size: "2Gi",
		AccessMode: "ReadWriteOnce", Status: "Available", Handle: "/etc/shadow",
	}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if resp.Volume.Handle != "/var/lib/rune/v/ns/data" {
		t.Fatalf("client rewrote Handle to %q", resp.Volume.Handle)
	}
	if resp.Volume.Id != "server-minted-id" {
		t.Fatalf("update changed the volume ID to %q", resp.Volume.Id)
	}
	if resp.Volume.Size != "2Gi" {
		t.Fatalf("legitimate Size change was lost: %q", resp.Volume.Size)
	}
}

// The update request carries no owner; a runeset-owned volume must keep its
// stamp, or the owning release sees it as replaced on its next cast.
func TestVolumeService_UpdateKeepsTheOwner(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	owner := &types.OwnedBy{Release: "app", Namespace: "ns", Manager: types.ManagerRuneset}
	seedRawVolume(t, svc, &types.Volume{
		ID: "v1", Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusAvailable, OwnedBy: owner,
	})
	_, err := svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: &generated.Volume{
		Name: "data", Namespace: "ns", StorageClassName: "local", Size: "2Gi", AccessMode: "ReadWriteOnce",
	}})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := svc.repo.Get(ctx, "ns", "data")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.OwnedBy, owner) {
		t.Fatalf("update dropped the owner: got %+v", got.OwnedBy)
	}
}

// A Failed volume that already has storage is not provisioned again on
// retry: that would replace its handle and leak the storage.
func TestRetryProvision_KeepsAVolumeWithStorageAvailable(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	seedRawVolume(t, svc, &types.Volume{
		ID: "v1", Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusFailed,
		StatusReason: "StorageClassChanged", Handle: "/made/by/local",
	})
	resp, err := svc.RetryProvisionVolume(ctx, &generated.RetryProvisionVolumeRequest{Name: "data", Namespace: "ns"})
	if err != nil {
		t.Fatalf("retry-provision: %v", err)
	}
	if resp.Volume.Status != string(types.VolumeStatusAvailable) {
		t.Fatalf("a volume with storage went to %q, want Available", resp.Volume.Status)
	}
	if resp.Volume.Handle != "/made/by/local" {
		t.Fatalf("handle changed to %q", resp.Volume.Handle)
	}
}

func TestVolumeService_UpdateRefusesAClassChangeOnAProvisionedVolume(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	seedRawVolume(t, svc, &types.Volume{
		ID: "v1", Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusAvailable, Handle: "/h",
	})
	_, err := svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: &generated.Volume{
		Name: "data", Namespace: "ns", StorageClassName: "local-host", Size: "1Gi", AccessMode: "ReadWriteOnce",
	}})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("want FailedPrecondition, got %v", err)
	}
	for _, want := range []string{`"local"`, `"local-host"`, "create a new volume"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("message %q lacks %s", err.Error(), want)
		}
	}
	got, err := svc.repo.Get(ctx, "ns", "data")
	if err != nil || got.StorageClassName != "local" {
		t.Fatalf("class was written: %+v %v", got, err)
	}
}

func TestRetryProvision_RefusesAVolumeWithStorageThatFailedOtherwise(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	seedRawVolume(t, svc, &types.Volume{
		ID: "v1", Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi",
		AccessMode: types.AccessModeRWO, Status: types.VolumeStatusFailed, StatusReason: "SomethingElse", Handle: "/h",
	})
	_, err := svc.RetryProvisionVolume(ctx, &generated.RetryProvisionVolumeRequest{Name: "data", Namespace: "ns"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("want FailedPrecondition, got %v", err)
	}
}

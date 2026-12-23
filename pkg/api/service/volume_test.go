package service

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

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
// volume an instance may still be running on is refused; with --force, or
// once no instance uses it, the bind state is cleared and the volume is
// moved to Available.
func TestVolumeServiceDetach(t *testing.T) {
	ctx := context.Background()
	bound := func(svc *VolumeService) {
		seedRawVolume(t, svc, &types.Volume{
			Name: "bound", Namespace: "ns", StorageClassName: "local",
			Size: "1Gi", AccessMode: types.AccessModeRWO,
			Status: types.VolumeStatusAvailable, BoundClaim: "ns/api-0", BoundNode: "n1",
			Handle: "/var/lib/rune/v/ns/bound", OwnerService: "ns/svc",
		})
	}
	user := func(svc *VolumeService, st types.InstanceStatus) {
		in := &types.Instance{ID: "id-0", Name: "api-0", Namespace: "ns", NodeID: "n1", Status: st,
			Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{{Name: "data", VolumeName: "bound", VolumeNamespace: "ns"}}}}
		if err := svc.store.Create(ctx, types.ResourceTypeInstance, "ns", in.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	cleared := func(resp *generated.VolumeResponse) {
		t.Helper()
		if resp.Volume.BoundClaim != "" || resp.Volume.BoundNode != "" || resp.Volume.OwnerService != "" {
			t.Fatalf("expected bind state cleared, got %+v", resp.Volume)
		}
		if resp.Volume.Status != "Available" {
			t.Fatalf("expected Available after detach, got %q", resp.Volume.Status)
		}
	}

	t.Run("plain detach is refused while an instance uses the volume", func(t *testing.T) {
		svc := newVolumeTestService(t)
		bound(svc)
		user(svc, types.InstanceStatusRunning)
		_, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns"})
		if st, ok := status.FromError(err); !ok || st.Code() != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition, got %v", err)
		}
		if !strings.Contains(err.Error(), "in use by instance ns/api-0 (Running)") {
			t.Fatalf("unexpected message: %v", err)
		}
	})
	t.Run("force detach clears it anyway", func(t *testing.T) {
		svc := newVolumeTestService(t)
		bound(svc)
		user(svc, types.InstanceStatusRunning)
		resp, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns", Force: true})
		if err != nil {
			t.Fatalf("force detach: %v", err)
		}
		cleared(resp)
	})
	t.Run("plain detach is allowed once no instance uses it", func(t *testing.T) {
		svc := newVolumeTestService(t)
		bound(svc)
		user(svc, types.InstanceStatusStopped)
		resp, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns"})
		if err != nil {
			t.Fatalf("plain detach: %v", err)
		}
		cleared(resp)
	})
	t.Run("force detach with no users", func(t *testing.T) {
		svc := newVolumeTestService(t)
		bound(svc)
		resp, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "bound", Namespace: "ns", Force: true})
		if err != nil {
			t.Fatalf("force detach: %v", err)
		}
		cleared(resp)
	})
	t.Run("missing volume is NotFound", func(t *testing.T) {
		svc := newVolumeTestService(t)
		_, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "nope", Namespace: "ns"})
		if st, ok := status.FromError(err); !ok || st.Code() != codes.NotFound {
			t.Fatalf("expected NotFound, got %v", err)
		}
	})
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

// bindingRaceStore binds the volume again just before the detach writes.
type bindingRaceStore struct {
	store.Store
	once sync.Once
}

func (s *bindingRaceStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.once.Do(func() {
			var v types.Volume
			_ = s.Store.UpdateFunc(ctx, rt, ns, name, &v, func() error {
				v.BoundNode, v.BoundClaim = "n2", "ns/api-1"
				return nil
			})
		})
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A plain detach must not clear a binding made after it checked for users.
func TestVolumeServiceDetachRefusesARebind(t *testing.T) {
	ctx := context.Background()
	svc := newVolumeTestService(t)
	seedRawVolume(t, svc, &types.Volume{
		Name: "vol", Namespace: "ns", StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO,
		Status: types.VolumeStatusAvailable, BoundClaim: "ns/gone", BoundNode: "n1", Handle: "/v",
	})
	svc.store = &bindingRaceStore{Store: svc.store}

	_, err := svc.DetachVolume(ctx, &generated.DetachVolumeRequest{Name: "vol", Namespace: "ns"})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.Aborted {
		t.Fatalf("expected Aborted, got %v", err)
	}
	var v types.Volume
	if err := svc.store.Get(ctx, types.ResourceTypeVolume, "ns", "vol", &v); err != nil {
		t.Fatal(err)
	}
	if v.BoundNode != "n2" || v.BoundClaim != "ns/api-1" {
		t.Fatalf("the new binding was cleared: %+v", v)
	}
}

// deleteFixture seeds volume ns/data bound to n1 for instance ns/api-0,
// which is in userStatus.
func deleteFixture(t *testing.T, userStatus types.InstanceStatus) *VolumeService {
	t.Helper()
	svc := newVolumeTestService(t)
	seedRawVolume(t, svc, &types.Volume{
		Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO,
		Status: types.VolumeStatusAvailable, BoundClaim: "ns/api-0", BoundNode: "n1", Handle: "/v",
	})
	in := &types.Instance{ID: "id-0", Name: "api-0", Namespace: "ns", NodeID: "n1", Status: userStatus}
	if err := svc.store.Create(context.Background(), types.ResourceTypeInstance, "ns", in.ID, in); err != nil {
		t.Fatal(err)
	}
	return svc
}

// storedDeleteFixture returns ns/data as stored, and whether it exists.
func storedDeleteFixture(t *testing.T, svc *VolumeService) (types.Volume, bool) {
	t.Helper()
	var v types.Volume
	err := svc.store.Get(context.Background(), types.ResourceTypeVolume, "ns", "data", &v)
	if err != nil && !store.IsNotFoundError(err) {
		t.Fatal(err)
	}
	return v, err == nil
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if st, ok := status.FromError(err); !ok || st.Code() != want {
		t.Fatalf("expected %s, got %v", want, err)
	}
}

func TestVolumeServiceDeleteRefusesWhileInUse(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusRunning)
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), "in use by instance ns/api-0 (Running) on node n1") {
		t.Fatalf("unexpected message: %v", err)
	}
	v, ok := storedDeleteFixture(t, svc)
	if !ok || v.Status != types.VolumeStatusAvailable {
		t.Fatalf("a refused delete touched the volume: exists=%v %+v", ok, v)
	}
}

func TestVolumeServiceDeleteAllowedWithNoUsers(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	if _, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := storedDeleteFixture(t, svc); ok {
		t.Fatal("volume still there")
	}
}

func TestVolumeServiceDeleteForce(t *testing.T) {
	for _, st := range []types.InstanceStatus{types.InstanceStatusRunning, types.InstanceStatusStopped} {
		t.Run(string(st), func(t *testing.T) {
			svc := deleteFixture(t, st)
			if _, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns", Force: true}); err != nil {
				t.Fatalf("force delete: %v", err)
			}
			if _, ok := storedDeleteFixture(t, svc); ok {
				t.Fatal("volume still there")
			}
		})
	}
}

// A bind that lands after the users check aborts the delete.
func TestVolumeServiceDeleteRefusesARebind(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	svc.store = &bindingRaceStore{Store: svc.store}
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.Aborted)
	v, ok := storedDeleteFixture(t, svc)
	if !ok || v.BoundClaim != "ns/api-1" || v.Status != types.VolumeStatusAvailable {
		t.Fatalf("the new binding was disturbed: exists=%v %+v", ok, v)
	}
}

func TestVolumeServiceDeleteMissing(t *testing.T) {
	svc := newVolumeTestService(t)
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "nope", Namespace: "ns"})
	wantCode(t, err, codes.NotFound)
}

// touchRaceStore rewrites the volume, binding unchanged, just before the
// delete's fence: a bind that keeps the binding as it is.
type touchRaceStore struct {
	store.Store
	once sync.Once
}

func (s *touchRaceStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		s.once.Do(func() {
			var v types.Volume
			_ = s.Store.UpdateFunc(ctx, rt, ns, name, &v, func() error {
				v.UpdatedAt = v.UpdatedAt.Add(time.Second)
				return nil
			})
		})
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

func TestVolumeServiceDeleteRefusesABindThatKeepsTheBinding(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	svc.store = &touchRaceStore{Store: svc.store}
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.Aborted)
	if v, ok := storedDeleteFixture(t, svc); !ok || v.Status != types.VolumeStatusAvailable {
		t.Fatalf("the volume was disturbed: exists=%v %+v", ok, v)
	}
}

// statusAtDeleteStore records the volume's status when it is deleted.
type statusAtDeleteStore struct {
	store.Store
	seen types.VolumeStatus
}

func (s *statusAtDeleteStore) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume {
		var v types.Volume
		if err := s.Store.Get(ctx, rt, ns, name, &v); err == nil {
			s.seen = v.Status
		}
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

// writeBeforeDeleteStore writes the volume once, just before deleting it.
type writeBeforeDeleteStore struct {
	store.Store
}

func (s *writeBeforeDeleteStore) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	var v types.Volume
	if err := s.Store.UpdateFunc(ctx, rt, ns, name, &v, func() error {
		v.UpdatedAt = v.UpdatedAt.Add(time.Second)
		return nil
	}); err != nil {
		return err
	}
	return s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
}

// The delete removes only the record it fenced: a write after the fence
// is something its check has not seen.
func TestVolumeServiceDeleteRefusesAWriteAfterTheFence(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	svc.store = &writeBeforeDeleteStore{Store: svc.store}
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.Aborted)
	if v, ok := storedDeleteFixture(t, svc); !ok || v.Status != types.VolumeStatusReleased {
		t.Fatalf("want the fenced row kept, got exists=%v %+v", ok, v)
	}
}

// A plain delete fences the volume before deleting it, so a bind that
// comes after its check is refused.
func TestVolumeServiceDeleteFencesFirst(t *testing.T) {
	rec := &statusAtDeleteStore{Store: store.NewTestStoreWithOptions(store.StoreOptions{
		ConfigLimits: store.Limits{MaxObjectBytes: 1 << 20, MaxKeyNameLength: 256},
	})}
	svc := NewVolumeService(rec, log.GetDefaultLogger())
	seedRawVolume(t, svc, &types.Volume{
		Name: "data", Namespace: "ns", StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO,
		Status: types.VolumeStatusAvailable, BoundClaim: "ns/api-0", BoundNode: "n1", Handle: "/v",
	})
	if _, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if rec.seen != types.VolumeStatusReleased {
		t.Fatalf("deleted while %q; want it fenced as Released first", rec.seen)
	}
}

// A plain detach aborts on a bind that shares the volume without moving
// the binding: that bind may bring a user the detach did not see.
func TestVolumeServiceDetachRefusesABindThatKeepsTheBinding(t *testing.T) {
	svc := deleteFixture(t, types.InstanceStatusStopped)
	svc.store = &touchRaceStore{Store: svc.store}
	_, err := svc.DetachVolume(context.Background(), &generated.DetachVolumeRequest{Name: "data", Namespace: "ns"})
	wantCode(t, err, codes.Aborted)
	if v, _ := storedDeleteFixture(t, svc); v.BoundNode != "n1" || v.BoundClaim != "ns/api-0" {
		t.Fatalf("the binding was cleared: %+v", v)
	}
}

// startedMeanwhile is a store in which a service finishes its initialization
// just before a volume update is written.
type startedMeanwhile struct {
	store.Store
	done bool
}

func (s *startedMeanwhile) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target any, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume && !s.done {
		s.done = true
		var v types.Volume
		if err := s.Store.UpdateFunc(ctx, rt, ns, name, &v, func() error {
			v.Initializing = nil
			v.InitializedFor = map[string]time.Time{"default/id": time.Unix(1, 0).UTC()}
			v.Status, v.OwnedBy = types.VolumeStatusBound, &types.OwnedBy{Release: "app", Namespace: "ns", Manager: types.ManagerRuneset}
			return nil
		}); err != nil {
			return err
		}
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// Otherwise the next start would run the init steps on the service's data.
func TestVolumeService_UpdateKeepsAnInitializationThatJustFinished(t *testing.T) {
	st := &startedMeanwhile{Store: store.NewTestStore()}
	svc := NewVolumeService(st, log.GetDefaultLogger())
	ctx := context.Background()
	seedRawVolume(t, svc, &types.Volume{ID: "v", Name: "data", Namespace: "ns", Size: "1Gi", StorageClassName: "local",
		AccessMode: types.AccessModeRWO, Initializing: map[string]types.VolumeInit{"default/db": {Dirs: map[string]types.DirInit{".": {}}}}})
	resp, err := svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: &generated.Volume{
		Name: "data", Namespace: "ns", Size: "2Gi", StorageClassName: "local", AccessMode: string(types.AccessModeRWO),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Volume.Status != string(types.VolumeStatusBound) {
		t.Fatalf("answered with the old status %q", resp.Volume.Status)
	}
	got, err := svc.repo.Get(ctx, "ns", "data")
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != "2Gi" || len(got.Initializing) != 0 || len(got.InitializedFor) != 1 {
		t.Fatalf("size %s, initializing %v, initialized %v", got.Size, got.Initializing, got.InitializedFor)
	}
	if got.OwnedBy == nil {
		t.Fatal("took the volume from the release that had just adopted it")
	}
}

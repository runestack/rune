// VolumeService — namespace-scoped gRPC handlers for Volume resources.
package service

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/storage/driver"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// VolumeService implements generated.VolumeServiceServer.
type VolumeService struct {
	generated.UnimplementedVolumeServiceServer
	store         store.Store
	repo          *repos.VolumeRepo
	nsRepo        *repos.NamespaceRepo
	scRepo        *repos.StorageClassRepo
	driverConfigs map[string]map[string]any
	logger        log.Logger

	// drivers memoizes driver instances for the read-path usage
	// enrichment (see volume_usage.go). Guarded by driverMu.
	driverMu sync.Mutex
	drivers  map[string]driver.Driver

	// admission checks the references a Volume's parameters make into other
	// namespaces. Nil (auth off) admits everything.
	admission *authz.Gate
}

// SetAdmission installs the reference admission gate. Wired by the API
// server when authentication is on.
func (s *VolumeService) SetAdmission(g *authz.Gate) { s.admission = g }

// admitVolume maps an admission denial onto PermissionDenied.
func admitVolume(ctx context.Context, g *authz.Gate, v *types.Volume) error {
	if err := g.AdmitVolume(ctx, v); err != nil {
		if authz.IsDenied(err) {
			return status.Error(codes.PermissionDenied, err.Error())
		}
		return status.Errorf(codes.Internal, "admission: %v", err)
	}
	return nil
}

// VolumeServiceOption configures optional VolumeService behaviour.
type VolumeServiceOption func(*VolumeService)

// WithDriverConfigs supplies the runefile [storage.drivers] map so the
// service can perform driver-capability lint at the write path (e.g.
// reject Volumes whose AccessMode is not in the driver's
// Capabilities.AccessModes, or whose local-host hostPath is outside the
// runefile allowlist). Optional — when omitted, driver-capability lint
// is skipped and the controller surfaces capability errors at provision
// time instead.
func WithDriverConfigs(cfg map[string]map[string]any) VolumeServiceOption {
	return func(s *VolumeService) { s.driverConfigs = cfg }
}

// ValidateVolume applies the checks CreateVolume does to v, for another
// writer of volumes such as a cast.
func (s *VolumeService) ValidateVolume(ctx context.Context, v *types.Volume) error {
	return s.validateAgainstStorageClass(ctx, v)
}

// NewVolumeService constructs a VolumeService.
func NewVolumeService(st store.Store, logger log.Logger, opts ...VolumeServiceOption) *VolumeService {
	s := &VolumeService{
		store:  st,
		repo:   repos.NewVolumeRepo(st),
		nsRepo: repos.NewNamespaceRepo(st),
		scRepo: repos.NewStorageClassRepo(st),
		logger: logger.WithComponent("volume-service"),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *VolumeService) CreateVolume(ctx context.Context, req *generated.CreateVolumeRequest) (*generated.VolumeResponse, error) {
	if req.Volume == nil {
		return nil, status.Error(codes.InvalidArgument, "volume is required")
	}
	v, err := protoToVolume(req.Volume)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid volume: %v", err)
	}
	v.Namespace = types.NS(v.Namespace)
	// Before ensureNamespaceExists, so a denied request creates nothing.
	if err := admitVolume(ctx, s.admission, v); err != nil {
		return nil, err
	}
	if err := ensureNamespaceExists(ctx, s.nsRepo, v.Namespace, req.EnsureNamespace); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "ensure namespace: %v", err)
	}
	if err := s.validateAgainstStorageClass(ctx, v); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// Handle, Status and the binding fields are the control plane's to set:
	// a client-chosen Handle on an Available volume skips provisioning and
	// is bind-mounted verbatim. Clear them so the controller provisions.
	types.ZeroServerOwnedVolumeFields(v)
	if err := s.repo.Create(ctx, v); err != nil {
		if store.IsAlreadyExistsError(err) {
			return nil, status.Errorf(codes.AlreadyExists, "volume already exists: %s/%s", v.Namespace, v.Name)
		}
		s.logger.Error("create volume failed", log.Err(err), log.Str("ns", v.Namespace), log.Str("name", v.Name))
		return nil, status.Errorf(codes.Internal, "create: %v", err)
	}
	return &generated.VolumeResponse{
		Volume: volumeToProto(v),
		Status: &generated.Status{Code: int32(codes.OK)},
	}, nil
}

func (s *VolumeService) GetVolume(ctx context.Context, req *generated.GetVolumeRequest) (*generated.VolumeResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	v, err := s.repo.Get(ctx, types.NS(req.Namespace), req.Name)
	if err != nil {
		if store.IsNotFoundError(err) {
			return nil, status.Errorf(codes.NotFound, "volume not found: %s/%s", req.Namespace, req.Name)
		}
		return nil, status.Errorf(codes.Internal, "get: %v", err)
	}
	s.enrichVolumesUsage(ctx, []*types.Volume{v})
	return &generated.VolumeResponse{
		Volume:            volumeToProto(v),
		Status:            &generated.Status{Code: int32(codes.OK)},
		CanAbandonStorage: true,
	}, nil
}

func (s *VolumeService) UpdateVolume(ctx context.Context, req *generated.UpdateVolumeRequest) (*generated.VolumeResponse, error) {
	if req.Volume == nil {
		return nil, status.Error(codes.InvalidArgument, "volume is required")
	}
	v, err := protoToVolume(req.Volume)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid volume: %v", err)
	}
	v.Namespace = types.NS(v.Namespace)
	if err := s.validateAgainstStorageClass(ctx, v); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if err := admitVolume(ctx, s.admission, v); err != nil {
		return nil, err
	}
	// The control-plane fields are the server's: take them from the stored
	// volume, never the request, so an update cannot rewrite the Handle or
	// flip Status to Available.
	stored, err := s.repo.Get(ctx, v.Namespace, v.Name)
	if err != nil {
		if store.IsNotFoundError(err) {
			return nil, status.Errorf(codes.NotFound, "volume not found: %s/%s", v.Namespace, v.Name)
		}
		return nil, status.Errorf(codes.Internal, "get: %v", err)
	}
	types.CarryServerOwnedVolumeFields(stored, v)
	// UpdateIf takes them from the volume as it is when this is written, except
	// OwnedBy: a stale Initializing would let an init step run on a service's data.
	if err := s.repo.UpdateIf(ctx, v, func(cur *types.Volume) error {
		types.CarryServerOwnedVolumeFields(cur, v)
		if v.StorageClassName == "" {
			v.StorageClassName = cur.StorageClassName
		}
		v.CreatedAt, v.UpdatedAt = cur.CreatedAt, time.Now()
		return nil
	}, store.WithSource(store.EventSourceAPI)); err != nil {
		if errors.Is(err, types.ErrStorageClassImmutable) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		if store.IsNotFoundError(err) {
			return nil, status.Errorf(codes.NotFound, "volume not found: %s/%s", v.Namespace, v.Name)
		}
		s.logger.Error("update volume failed", log.Err(err), log.Str("ns", v.Namespace), log.Str("name", v.Name))
		return nil, status.Errorf(codes.Internal, "update: %v", err)
	}
	return &generated.VolumeResponse{
		Volume: volumeToProto(v),
		Status: &generated.Status{Code: int32(codes.OK)},
	}, nil
}

// errDeleteRaced aborts a plain delete whose volume's binding changed after
// its users were checked.
var errDeleteRaced = errors.New("volume binding changed during delete")

// setDeletePolicy gives v the reclaim policy that req asks for. It refuses a
// volume that is kept, unless req confirms the delete or leaves the
// storage.
func setDeletePolicy(v *types.Volume, req *generated.DeleteVolumeRequest) error {
	switch {
	case req.AbandonStorage:
		v.ReclaimPolicy = types.ReclaimPolicyRetain
	case v.Kept != nil && !req.ConfirmKept:
		effect := "leaves its storage without a record"
		if v.OwnReclaimPolicy() == types.ReclaimPolicyDelete {
			effect = "destroys its storage"
		}
		return status.Errorf(codes.FailedPrecondition,
			"delete: volume %s is kept %s, and deleting it %s. Use a rune CLI that asks for confirmation, or pass --yes to it",
			v, v.Kept.Why(), effect)
	default:
		v.EndKeep()
	}
	return nil
}

// prepareForcedDelete sets the reclaim policy of a volume that may be in use.
func (s *VolumeService) prepareForcedDelete(ctx context.Context, namespace string, req *generated.DeleteVolumeRequest) error {
	var stored types.Volume
	err := s.store.UpdateFunc(ctx, types.ResourceTypeVolume, namespace, req.Name, &stored, func() error {
		if stored.Kept == nil && !req.AbandonStorage {
			return store.ErrSkipUpdate
		}
		return setDeletePolicy(&stored, req)
	}, store.WithSource(store.EventSourceAPI))
	return volumeDeleteError(err, namespace, req.Name)
}

// volumeDeleteError gives err the status a client expects, if it has none.
func volumeDeleteError(err error, namespace, name string) error {
	if _, ok := status.FromError(err); ok { // also if err is nil
		return err
	}
	if errors.Is(err, store.ErrNotFound) {
		return status.Errorf(codes.NotFound, "volume not found: %s/%s", namespace, name)
	}
	return status.Errorf(codes.Internal, "delete: %v", err)
}

// DeleteVolume deletes a volume row; the agent then unmounts it and the
// reclaim policy runs. Without force it refuses while an instance that may
// be running uses the volume, since the unmount would happen under it.
func (s *VolumeService) DeleteVolume(ctx context.Context, req *generated.DeleteVolumeRequest) (*generated.Status, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	ns := types.NS(req.Namespace)
	var fencedAt time.Time
	var err error
	if req.Force {
		err = s.prepareForcedDelete(ctx, ns, req)
	} else {
		fencedAt, err = s.fenceUnusedVolume(ctx, ns, req)
	}
	if err != nil {
		return nil, err
	}
	// Delete only the record as fenced: a write since then, which no bind
	// makes to a Released volume, is something this delete has not checked.
	// A forced one goes ahead, unless the volume was marked as kept
	// meanwhile, or would lose storage that has to stay.
	var stored types.Volume
	err = s.store.DeleteFunc(ctx, types.ResourceTypeVolume, ns, req.Name, &stored, func() error {
		changed := stored.Status != types.VolumeStatusReleased || !stored.UpdatedAt.Equal(fencedAt)
		if req.Force {
			changed = stored.Kept != nil && !req.AbandonStorage ||
				req.AbandonStorage && stored.ReclaimPolicy != types.ReclaimPolicyRetain
		}
		if changed {
			return errDeleteRaced
		}
		return nil
	}, store.WithSource(store.EventSourceAPI))
	switch {
	case err == nil:
		return &generated.Status{Code: int32(codes.OK)}, nil
	case errors.Is(err, store.ErrNotFound):
		return nil, status.Errorf(codes.NotFound, "volume not found: %s/%s", req.Namespace, req.Name)
	case errors.Is(err, errDeleteRaced):
		return nil, status.Errorf(codes.Aborted, "delete: volume %s/%s changed while deleting; run the delete again",
			req.Namespace, req.Name)
	default:
		return nil, status.Errorf(codes.Internal, "delete: the row of volume %s/%s remains; run the delete again: %v",
			req.Namespace, req.Name, err)
	}
}

func (s *VolumeService) ListVolumes(ctx context.Context, req *generated.ListVolumesRequest) (*generated.ListVolumesResponse, error) {
	vols, err := s.repo.List(ctx, types.NS(req.Namespace))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list: %v", err)
	}
	matched := make([]*types.Volume, 0, len(vols))
	for _, v := range vols {
		if !matchLabels(v.Labels, req.LabelSelector) {
			continue
		}
		if !matchVolumeFieldSelector(v, req.FieldSelector) {
			continue
		}
		matched = append(matched, v)
	}
	s.enrichVolumesUsage(ctx, matched)
	out := make([]*generated.Volume, 0, len(matched))
	for _, v := range matched {
		out = append(out, volumeToProto(v))
	}
	return &generated.ListVolumesResponse{
		Volumes: out,
		Status:  &generated.Status{Code: int32(codes.OK)},
	}, nil
}

// matchVolumeFieldSelector supports a small set of well-known field paths
// commonly used to filter volume listings.
func matchVolumeFieldSelector(v *types.Volume, sel map[string]string) bool {
	for k, want := range sel {
		var got string
		switch k {
		case "name", "metadata.name":
			got = v.Name
		case "namespace", "metadata.namespace":
			got = v.Namespace
		case "status", "status.phase":
			got = string(v.Status)
		case "storageClassName", "spec.storageClassName":
			got = v.StorageClassName
		case "ownerService":
			got = v.OwnerService
		case "boundNode":
			got = v.BoundNode
		default:
			// Unknown selector keys do not match anything.
			return false
		}
		if got != want {
			return false
		}
	}
	return true
}

func volumeToProto(v *types.Volume) *generated.Volume {
	if v == nil {
		return nil
	}
	out := &generated.Volume{
		Id:               v.ID,
		Name:             v.Name,
		Namespace:        v.Namespace,
		Labels:           v.Labels,
		StorageClassName: v.StorageClassName,
		Size:             v.Size,
		AccessMode:       string(v.AccessMode),
		ReclaimPolicy:    string(v.ReclaimPolicy),
		Parameters:       v.Parameters,
		Handle:           v.Handle,
		OwnerService:     v.OwnerService,
		BoundNode:        v.BoundNode,
		BoundClaim:       v.BoundClaim,
		Status:           string(v.Status),
		StatusReason:     v.StatusReason,
		Message:          v.Message,
		CreatedAt:        v.CreatedAt.Format(time.RFC3339),
		UpdatedAt:        v.UpdatedAt.Format(time.RFC3339),
		UsedBytes:        v.UsedBytes,
		CapacityBytes:    v.CapacityBytes,
	}
	if v.Kept != nil {
		out.Kept = &generated.VolumeKept{Since: v.Kept.Since.Format(time.RFC3339), ReclaimPolicy: string(v.Kept.ReclaimPolicy), Leftover: v.Kept.Leftover, Needed: v.Kept.Needed, Found: v.Kept.Found}
	}
	if v.SnapshotSchedule != nil {
		ret := v.SnapshotSchedule.Retention
		if ret < 0 {
			ret = 0
		} else if ret > math.MaxInt32 {
			ret = math.MaxInt32
		}
		out.SnapshotSchedule = &generated.SnapshotSchedule{
			Cron:      v.SnapshotSchedule.Cron,
			Retention: int32(ret), //nolint:gosec // bounds-checked above
		}
	}
	return out
}

func protoToVolume(p *generated.Volume) (*types.Volume, error) {
	if p == nil {
		return nil, nil
	}
	v := &types.Volume{
		ID:               p.Id,
		Name:             p.Name,
		Namespace:        p.Namespace,
		Labels:           p.Labels,
		StorageClassName: p.StorageClassName,
		Size:             p.Size,
		AccessMode:       types.AccessMode(p.AccessMode),
		ReclaimPolicy:    types.ReclaimPolicy(p.ReclaimPolicy),
		Parameters:       p.Parameters,
		Handle:           p.Handle,
		OwnerService:     p.OwnerService,
		BoundNode:        p.BoundNode,
		BoundClaim:       p.BoundClaim,
		Status:           types.VolumeStatus(p.Status),
		StatusReason:     p.StatusReason,
		Message:          p.Message,
	}
	if p.Kept != nil {
		v.Kept = &types.VolumeKept{ReclaimPolicy: types.ReclaimPolicy(p.Kept.ReclaimPolicy), Leftover: p.Kept.Leftover, Needed: p.Kept.Needed, Found: p.Kept.Found}
	}
	if p.SnapshotSchedule != nil {
		v.SnapshotSchedule = &types.SnapshotSchedule{
			Cron:      p.SnapshotSchedule.Cron,
			Retention: int(p.SnapshotSchedule.Retention),
		}
	}
	return v, nil
}

// RetryProvisionVolume resets a Failed/Stalled volume back to Pending so
// the controller will attempt provisioning again. Volumes already in any
// other state are rejected with FailedPrecondition.
func (s *VolumeService) RetryProvisionVolume(ctx context.Context, req *generated.RetryProvisionVolumeRequest) (*generated.VolumeResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	v, err := s.repo.Get(ctx, types.NS(req.Namespace), req.Name)
	if err != nil {
		if store.IsNotFoundError(err) {
			return nil, status.Errorf(codes.NotFound, "volume not found: %s/%s", req.Namespace, req.Name)
		}
		return nil, status.Errorf(codes.Internal, "get: %v", err)
	}
	switch v.Status {
	case types.VolumeStatusFailed, types.VolumeStatusStalled:
		// allowed
	default:
		return nil, status.Errorf(codes.FailedPrecondition,
			"retry-provision: volume %s/%s is in %q (only Failed or Stalled may be retried)",
			v.Namespace, v.Name, v.Status)
	}
	// A volume that already has storage is never provisioned again: that
	// would replace its handle and leak the storage. The one Failed-with-storage
	// case that retry can settle is StorageClassChanged, where the record names
	// the class that made the storage; it goes back to Available, as detach
	// does. Any other cause is refused until someone looks at it.
	switch {
	case v.Handle == "":
		v.Status = types.VolumeStatusPending
	case v.StatusReason == types.VolumeReasonStorageClassChanged:
		v.Status = types.VolumeStatusAvailable
	default:
		return nil, status.Errorf(codes.FailedPrecondition,
			"retry-provision: volume %s/%s already has storage (handle %q) and failed with %s; it cannot be provisioned again; create a new volume",
			v.Namespace, v.Name, v.Handle, v.StatusReason)
	}
	v.StatusReason = ""
	v.Message = ""
	if err := s.repo.Update(ctx, v, store.WithSource(store.EventSourceAPI)); err != nil {
		s.logger.Error("retry-provision update failed", log.Err(err), log.Str("ns", v.Namespace), log.Str("name", v.Name))
		return nil, status.Errorf(codes.Internal, "update: %v", err)
	}
	return &generated.VolumeResponse{
		Volume: volumeToProto(v),
		Status: &generated.Status{Code: int32(codes.OK)},
	}, nil
}

// fenceUnusedVolume refuses while the volume has users, then marks it
// Released, provided the row is unchanged since it was read, and returns
// the UpdatedAt it stamped. Every bind
// writes the row, and only to an Available or Bound volume, so a bind that
// lands after the check either changes the row first (this returns
// Aborted) or is refused. The same write sets the reclaim policy for req.
func (s *VolumeService) fenceUnusedVolume(ctx context.Context, namespace string, req *generated.DeleteVolumeRequest) (time.Time, error) {
	name := req.Name
	v, err := s.repo.Get(ctx, namespace, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return time.Time{}, status.Errorf(codes.NotFound, "volume not found: %s/%s", namespace, name)
		}
		return time.Time{}, status.Errorf(codes.Internal, "get: %v", err)
	}
	// Before the users: a volume that may not go is the better reason.
	preview := *v
	if err := setDeletePolicy(&preview, req); err != nil {
		return time.Time{}, err
	}
	var instances []types.Instance
	if err := s.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
		return time.Time{}, status.Errorf(codes.Internal, "delete: check which instances use the volume: %v", err)
	}
	if users := types.VolumeUsers(*v, instances, ""); len(users) > 0 {
		u := users[0]
		return time.Time{}, status.Errorf(codes.FailedPrecondition,
			"delete: volume %s/%s is in use by instance %s/%s (%s) on node %s; `rune volume delete --force` deletes it anyway (data-loss risk)",
			v.Namespace, v.Name, u.Namespace, u.Name, u.Status, v.BoundNode)
	}
	var stored types.Volume
	err = s.store.UpdateFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		// Every bind writes the row, even one that keeps the binding, so
		// any write since the read may be a bind this check did not see.
		if stored.BoundNode != v.BoundNode || stored.BoundClaim != v.BoundClaim || !stored.UpdatedAt.Equal(v.UpdatedAt) {
			return errDeleteRaced
		}
		if err := setDeletePolicy(&stored, req); err != nil {
			return err
		}
		stored.Status = types.VolumeStatusReleased
		stored.StatusReason = "Deleting"
		stored.Message = "being deleted"
		stored.UpdatedAt = time.Now()
		return nil
	}, store.WithSource(store.EventSourceAPI))
	switch {
	case errors.Is(err, errDeleteRaced):
		return time.Time{}, status.Errorf(codes.Aborted, "delete: volume %s/%s changed while deleting; retry", v.Namespace, v.Name)
	case err != nil:
		return time.Time{}, volumeDeleteError(err, namespace, name)
	}
	return stored.UpdatedAt, nil
}

// errDetachRaced aborts a plain detach whose volume's binding changed after
// its users were checked.
var errDetachRaced = errors.New("volume binding changed during detach")

// DetachVolume clears bind state on a volume so a replacement instance can
// attach it. Without force=true it refuses while an instance that may be
// running uses the volume: clearing the binding unmounts it under that
// instance, and lets another node bind it. With force=true the caller
// assumes that risk (the usual reason is a holder stuck on a lost node);
// bind state is cleared regardless and the volume is moved to Available.
func (s *VolumeService) DetachVolume(ctx context.Context, req *generated.DetachVolumeRequest) (*generated.VolumeResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	v, err := s.repo.Get(ctx, types.NS(req.Namespace), req.Name)
	if err != nil {
		if store.IsNotFoundError(err) {
			return nil, status.Errorf(codes.NotFound, "volume not found: %s/%s", req.Namespace, req.Name)
		}
		return nil, status.Errorf(codes.Internal, "get: %v", err)
	}
	if !req.Force {
		var instances []types.Instance
		if err := s.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
			return nil, status.Errorf(codes.Internal, "detach: check which instances use the volume: %v", err)
		}
		if users := types.VolumeUsers(*v, instances, ""); len(users) > 0 {
			u := users[0]
			return nil, status.Errorf(codes.FailedPrecondition,
				"detach: volume %s/%s is in use by instance %s/%s (%s); pass --force to override (data-loss risk)",
				v.Namespace, v.Name, u.Namespace, u.Name, u.Status)
		}
	}
	// Only the detach fields, on the record as stored. A plain detach also
	// requires the row it checked: every bind writes it, even one that
	// shares the binding, and may bring a user it has not seen.
	var stored types.Volume
	err = s.store.UpdateFunc(ctx, types.ResourceTypeVolume, v.Namespace, v.Name, &stored, func() error {
		if !req.Force && (stored.BoundNode != v.BoundNode || stored.BoundClaim != v.BoundClaim || !stored.UpdatedAt.Equal(v.UpdatedAt)) {
			return errDetachRaced
		}
		stored.BoundClaim = ""
		stored.BoundNode = ""
		// Drop OwnerService too so reclaim no longer fires when its parent
		// service is later deleted; an operator who detaches has taken
		// explicit ownership.
		stored.OwnerService = ""
		if stored.Handle != "" {
			stored.Status = types.VolumeStatusAvailable
		} else {
			stored.Status = types.VolumeStatusPending
		}
		stored.StatusReason = ""
		stored.Message = ""
		stored.UpdatedAt = time.Now()
		return nil
	}, store.WithSource(store.EventSourceAPI))
	if errors.Is(err, errDetachRaced) {
		return nil, status.Errorf(codes.Aborted, "detach: volume %s/%s changed while detaching; retry", v.Namespace, v.Name)
	}
	if err != nil {
		s.logger.Error("detach update failed", log.Err(err), log.Str("ns", v.Namespace), log.Str("name", v.Name))
		return nil, status.Errorf(codes.Internal, "update: %v", err)
	}
	v = &stored
	return &generated.VolumeResponse{
		Volume: volumeToProto(v),
		Status: &generated.Status{Code: int32(codes.OK)},
	}, nil
}

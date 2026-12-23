package client

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type keepVolumesSvc struct {
	generated.ReleaseServiceClient
	release *generated.Release
	err     error
	deletes []*generated.DeleteReleaseRequest
	canKeep bool
	answer  generated.DeleteReleaseResponse
	strays  []*generated.OwnerRef
}

func (s *keepVolumesSvc) GetRelease(_ context.Context, req *generated.GetReleaseRequest, _ ...grpc.CallOption) (*generated.ReleaseResponse, error) {
	resp := &generated.ReleaseResponse{Release: s.release, CanKeepVolumes: s.canKeep}
	if req.Strays {
		resp.Strays = s.strays
	}
	return resp, s.err
}

func TestGetRelease_WhatIsLeft(t *testing.T) {
	ref := func(name string) *generated.OwnerRef {
		return &generated.OwnerRef{ResourceType: "volume", Namespace: "default", Name: name}
	}
	svc := &keepVolumesSvc{release: &generated.Release{Name: "app", PendingPrune: []*generated.OwnerRef{ref("old")}}, strays: []*generated.OwnerRef{ref("stray")}}
	rc := &ReleaseClient{client: &Client{options: &ClientOptions{CallTimeout: time.Second}}, logger: log.NewTestLogger(), svc: svc}
	rel, strays, err := rc.GetReleaseWithStrays("default", "app")
	require.NoError(t, err)
	require.Equal(t, []types.OwnerRef{protoToOwnerRef(ref("old"))}, rel.PendingPrune)
	require.Equal(t, []types.OwnerRef{protoToOwnerRef(ref("stray"))}, strays)
}

func (s *keepVolumesSvc) DeleteRelease(_ context.Context, req *generated.DeleteReleaseRequest, _ ...grpc.CallOption) (*generated.DeleteReleaseResponse, error) {
	s.deletes = append(s.deletes, req)
	return &s.answer, nil
}

type volumeLister struct {
	generated.VolumeServiceClient
	volumes []*generated.Volume
	err     error
}

func (l *volumeLister) ListVolumes(_ context.Context, req *generated.ListVolumesRequest, _ ...grpc.CallOption) (*generated.ListVolumesResponse, error) {
	out := &generated.ListVolumesResponse{}
	for _, v := range l.volumes {
		if v.Namespace == req.Namespace {
			out.Volumes = append(out.Volumes, v)
		}
	}
	return out, l.err
}

// An older server would destroy the volumes instead of refusing.
func TestDeleteRelease_KeepVolumesRefusal(t *testing.T) {
	svc := &keepVolumesSvc{release: &generated.Release{Owns: []*generated.OwnerRef{
		{ResourceType: "service", Namespace: "default", Name: "db"}, {ResourceType: "service", Namespace: "b", Name: "web"},
	}}}
	vols := &volumeLister{volumes: []*generated.Volume{
		{Namespace: "default", Name: "data-db-0", OwnerService: "default/db", ReclaimPolicy: "delete"},
		{Namespace: "b", Name: "data-web-0", OwnerService: "b/web", ReclaimPolicy: "delete"},
	}}
	rc := &ReleaseClient{client: &Client{options: &ClientOptions{CallTimeout: time.Second}}, logger: log.NewTestLogger(), svc: svc, volumes: vols}

	del := func(keep, purge bool) error {
		_, marked, err := rc.DeleteRelease("default", "app", keep, purge)
		require.False(t, marked)
		return err
	}
	err := del(true, false)
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "\n  rune volume detach data-db-0 -n default\n  rune volume detach data-web-0 -n b")
	for _, code := range []codes.Code{codes.PermissionDenied, codes.NotFound, codes.Unavailable, codes.Internal} {
		vols.err = status.Error(code, "why it failed")
		require.ErrorContains(t, del(true, false), "why it failed")
		require.ErrorIs(t, del(true, false), types.ErrVolumesNotKept)
		svc.err, vols.err = vols.err, nil
		require.ErrorContains(t, del(true, false), "why it failed")
		require.ErrorIs(t, del(true, false), types.ErrVolumesNotKept)
		svc.err = nil
	}
	require.Empty(t, svc.deletes)

	require.NoError(t, del(false, false), "without the flag there is nothing to check")
	vols.volumes, vols.err = nil, nil
	require.NoError(t, del(true, false))
	require.Len(t, svc.deletes, 2)
	require.True(t, svc.deletes[1].KeepVolumes)

	svc.release = &generated.Release{Status: string(types.ReleaseStatusUninstalled)}
	require.ErrorContains(t, del(true, false), "deleted already")
	require.NoError(t, del(true, true), "purging removes only the record")
	require.Len(t, svc.deletes, 3)
}

// A newer server keeps them, so it is asked for all volumes, also of a deleted
// release, and says which.
func TestDeleteRelease_KeepVolumes(t *testing.T) {
	svc := &keepVolumesSvc{canKeep: true, release: &generated.Release{Status: string(types.ReleaseStatusUninstalled)}}
	svc.answer.KeptVolumes = []*generated.KeptVolume{{Namespace: "b", Name: "data-web-0", Size: "10Gi", Since: "2026-01-02T03:04:05Z"}}
	rc := &ReleaseClient{client: &Client{options: &ClientOptions{CallTimeout: time.Second}}, logger: log.NewTestLogger(), svc: svc}
	kept, marked, err := rc.DeleteRelease("default", "app", true, false)
	require.NoError(t, err)
	require.True(t, marked)
	require.Len(t, svc.deletes, 1)
	require.True(t, svc.deletes[0].KeepVolumes)
	require.Equal(t, []*types.Volume{{Namespace: "b", Name: "data-web-0", Size: "10Gi", Kept: &types.VolumeKept{Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}}, kept)
}

type volumeDeletes struct {
	generated.VolumeServiceClient
	err        error
	canAbandon bool
	deletes    []*generated.DeleteVolumeRequest
}

func (s *volumeDeletes) GetVolume(context.Context, *generated.GetVolumeRequest, ...grpc.CallOption) (*generated.VolumeResponse, error) {
	return &generated.VolumeResponse{Volume: &generated.Volume{}, CanAbandonStorage: s.canAbandon}, s.err
}

func (s *volumeDeletes) DeleteVolume(_ context.Context, req *generated.DeleteVolumeRequest, _ ...grpc.CallOption) (*generated.Status, error) {
	s.deletes = append(s.deletes, req)
	return &generated.Status{}, nil
}

// An older server ignores the request to leave the storage, and destroys it.
func TestDeleteVolume_AbandonStorage(t *testing.T) {
	svc := &volumeDeletes{}
	vc := &VolumeClient{client: &Client{options: &ClientOptions{CallTimeout: time.Second}}, logger: log.NewTestLogger(), svc: svc}
	abandon := DeleteVolumeOptions{AbandonStorage: true}
	require.ErrorContains(t, vc.DeleteVolume("default", "data", abandon), "nothing was deleted: this server is too old")
	svc.err = status.Error(codes.PermissionDenied, "why it failed")
	require.ErrorContains(t, vc.DeleteVolume("default", "data", abandon), "why it failed")
	require.Empty(t, svc.deletes)

	require.NoError(t, vc.DeleteVolume("default", "data", DeleteVolumeOptions{Force: true, ConfirmKept: true}))
	require.Equal(t, (&generated.DeleteVolumeRequest{Namespace: "default", Name: "data", Force: true, ConfirmKept: true}).String(), svc.deletes[0].String())
	svc.err, svc.canAbandon = nil, true
	require.NoError(t, vc.DeleteVolume("default", "data", abandon))
	require.True(t, svc.deletes[1].AbandonStorage)
}

func TestVolumeConversionHasTheMark(t *testing.T) {
	v := &types.Volume{Name: "data", Namespace: "default", ReclaimPolicy: types.ReclaimPolicyRetain,
		Kept: &types.VolumeKept{Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), ReclaimPolicy: types.ReclaimPolicyDelete, Leftover: true, Needed: true, Found: true}}
	require.Equal(t, v.Kept, ProtoToVolume(VolumeToProto(v)).Kept)
}

// Volumes are named in the order of the resources, so the same cast sends the
// same request.
func TestSpecToProto_Mounts(t *testing.T) {
	svc := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: "default", Name: "web"}
	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data-web-0"}
	claimed := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "b", Name: "shared"}
	got := specToProto(release.ReleaseSpec{Resources: []release.DesiredResource{{Ref: svc}, {Ref: vol}},
		Mounts: map[string]release.Mounted{svc.Key(): {Claimed: []types.OwnerRef{claimed}, Made: []types.OwnerRef{vol}}}})
	require.Len(t, got.Mounts, 1)
	require.Equal(t, "web", got.Mounts[0].Service.Name)
	require.Equal(t, ownerRefToProto(claimed).String(), got.Mounts[0].Volumes[0].String())
	require.Equal(t, ownerRefToProto(vol).String(), got.Mounts[0].Made[0].String())

	// A paused service mounts none, but needs those of its claimTemplate.
	paused := release.Options{Uses: map[string]release.Uses{svc.Key(): {Templates: map[string]types.ReclaimPolicy{"data": types.ReclaimPolicyDelete}}}}
	got = specToProto(release.ReleaseSpec{Resources: []release.DesiredResource{{Ref: svc}, {Ref: vol}}, Options: paused})
	require.Len(t, got.Mounts, 1)
	require.Equal(t, map[string]string{"data": "delete"}, got.Mounts[0].Templates)
}

// What an older server keeps.
func TestVolumesKept(t *testing.T) {
	rel := &types.Release{Namespace: "default", Name: "app", Owns: []types.OwnerRef{{ResourceType: types.ResourceTypeService, Namespace: "default", Name: "db"}, {ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "web"}}}
	vol := func(name, owner string, policy types.ReclaimPolicy) *types.Volume {
		return &types.Volume{Namespace: "default", Name: name, OwnerService: owner, ReclaimPolicy: policy}
	}
	fine := []*types.Volume{vol("a", "default/db", types.ReclaimPolicyRetain), vol("b", "default/db", ""), vol("c", "default/web", types.ReclaimPolicyDelete),
		vol("d", "other/db", types.ReclaimPolicyDelete), vol("e", "", types.ReclaimPolicyDelete)}
	require.NoError(t, volumesKept(rel, false, fine))
	err := volumesKept(rel, false, append(fine, vol("data-db-0", "default/db", types.ReclaimPolicyDelete), vol("data-db-1", "default/db", types.ReclaimPolicyDelete)))
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "\n  rune volume detach data-db-0 -n default\n  rune volume detach data-db-1 -n default")

	deleted := &types.Release{Namespace: "default", Name: "app", Status: types.ReleaseStatusUninstalled}
	err = volumesKept(deleted, false, nil)
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "release default/app is deleted already")
	require.NoError(t, volumesKept(deleted, true, nil), "purging removes only the record")
}

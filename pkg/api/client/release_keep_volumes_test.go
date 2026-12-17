package client

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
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
}

func (s *keepVolumesSvc) GetRelease(context.Context, *generated.GetReleaseRequest, ...grpc.CallOption) (*generated.ReleaseResponse, error) {
	return &generated.ReleaseResponse{Release: s.release}, s.err
}

func (s *keepVolumesSvc) DeleteRelease(_ context.Context, req *generated.DeleteReleaseRequest, _ ...grpc.CallOption) (*generated.Status, error) {
	s.deletes = append(s.deletes, req)
	return &generated.Status{}, nil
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

	err := rc.DeleteRelease("default", "app", true, false)
	require.ErrorIs(t, err, types.ErrVolumesNotKept)
	require.ErrorContains(t, err, "\n  rune volume detach data-db-0 -n default\n  rune volume detach data-web-0 -n b")
	for _, code := range []codes.Code{codes.PermissionDenied, codes.NotFound, codes.Unavailable, codes.Internal} {
		vols.err = status.Error(code, "why it failed")
		require.ErrorContains(t, rc.DeleteRelease("default", "app", true, false), "why it failed")
		require.ErrorIs(t, rc.DeleteRelease("default", "app", true, false), types.ErrVolumesNotKept)
		svc.err, vols.err = vols.err, nil
		require.ErrorContains(t, rc.DeleteRelease("default", "app", true, false), "why it failed")
		require.ErrorIs(t, rc.DeleteRelease("default", "app", true, false), types.ErrVolumesNotKept)
		svc.err = nil
	}
	require.Empty(t, svc.deletes)

	require.NoError(t, rc.DeleteRelease("default", "app", false, false), "without the flag there is nothing to check")
	vols.volumes, vols.err = nil, nil
	require.NoError(t, rc.DeleteRelease("default", "app", true, false))
	require.Len(t, svc.deletes, 2)
	require.True(t, svc.deletes[1].KeepVolumes)

	svc.release = &generated.Release{Status: string(types.ReleaseStatusUninstalled)}
	require.ErrorContains(t, rc.DeleteRelease("default", "app", true, false), "deleted already")
	require.NoError(t, rc.DeleteRelease("default", "app", true, true), "purging removes only the record")
	require.Len(t, svc.deletes, 3)
}

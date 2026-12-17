package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type keepVolumesSvc struct {
	generated.ReleaseServiceClient
	release *generated.Release
	deletes []*generated.DeleteReleaseRequest
}

func (s *keepVolumesSvc) GetRelease(context.Context, *generated.GetReleaseRequest, ...grpc.CallOption) (*generated.ReleaseResponse, error) {
	return &generated.ReleaseResponse{Release: s.release}, nil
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
	require.ErrorContains(t, err, "default/data-db-0, b/data-web-0.")
	vols.err = errors.New("unreachable")
	require.ErrorContains(t, rc.DeleteRelease("default", "app", true, false), "this command deleted nothing")
	require.Empty(t, svc.deletes)

	require.NoError(t, rc.DeleteRelease("default", "app", false, false), "without the flag there is nothing to check")
	vols.volumes, vols.err = nil, nil
	require.NoError(t, rc.DeleteRelease("default", "app", true, false))
	require.Len(t, svc.deletes, 2)
	require.True(t, svc.deletes[1].KeepVolumes)
}

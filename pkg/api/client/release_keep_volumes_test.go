package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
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
	return &generated.Status{Message: "careful", Details: []string{"default/data-db-0 delete", "default/data-db-1"}}, nil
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

// An older server accepts keep_volumes and still destroys volumes that services
// made, if their policy is delete.
func TestDeleteRelease_KeepVolumesOnAnOlderServer(t *testing.T) {
	svc := &keepVolumesSvc{release: &generated.Release{Owns: []*generated.OwnerRef{
		{ResourceType: "service", Namespace: "default", Name: "db"}, {ResourceType: "service", Namespace: "b", Name: "web"},
		{ResourceType: "volume", Namespace: "default", Name: "shared"},
	}}}
	vols := &volumeLister{}
	rc := &ReleaseClient{client: &Client{options: &ClientOptions{CallTimeout: time.Second}}, logger: log.NewTestLogger(), svc: svc, volumes: vols}

	vols.volumes = []*generated.Volume{
		{Namespace: "default", Name: "data-db-0", OwnerService: "default/db", ReclaimPolicy: "delete"},
		{Namespace: "b", Name: "data-web-0", OwnerService: "b/web", ReclaimPolicy: "delete"},
	}
	_, err := rc.DeleteRelease("default", "app", true, false)
	require.ErrorContains(t, err, "nothing was deleted")
	require.ErrorContains(t, err, "the data of b/data-web-0, default/data-db-0.")
	require.Empty(t, svc.deletes)
	_, err = rc.DeleteRelease("default", "app", false, false)
	require.NoError(t, err, "without keeping volumes there is nothing to check")
	require.Len(t, svc.deletes, 1)

	vols.err = errors.New("denied")
	_, err = rc.DeleteRelease("default", "app", true, false)
	require.ErrorContains(t, err, "nothing was deleted")
	require.Len(t, svc.deletes, 1)

	vols.err, vols.volumes = nil, []*generated.Volume{
		{Namespace: "default", Name: "data-db-0", OwnerService: "default/db", ReclaimPolicy: "retain"},
		{Namespace: "default", Name: "data-db-1", OwnerService: "default/db"},
		{Namespace: "default", Name: "data-other-0", OwnerService: "default/other", ReclaimPolicy: "delete"},
		{Namespace: "default", Name: "shared", ReclaimPolicy: "delete"},
	}
	_, err = rc.DeleteRelease("default", "app", true, false)
	require.NoError(t, err)
	require.Len(t, svc.deletes, 2)
}

func TestDeleteRelease_KeptVolumes(t *testing.T) {
	svc := &keepVolumesSvc{release: &generated.Release{KeepVolumes: proto.Bool(false), Owns: []*generated.OwnerRef{{ResourceType: "service", Namespace: "default", Name: "db"}}}}
	rc := &ReleaseClient{client: &Client{options: &ClientOptions{CallTimeout: time.Second}}, logger: log.NewTestLogger(), svc: svc,
		volumes: &volumeLister{err: errors.New("a server that keeps all volumes isn't asked for them")}}
	kept, err := rc.DeleteRelease("default", "app", true, false)
	require.NoError(t, err)
	assert.Equal(t, KeptVolumes{Warning: "careful", Volumes: []KeptVolume{
		{Namespace: "default", Name: "data-db-0", ReclaimPolicy: types.ReclaimPolicyDelete}, {Namespace: "default", Name: "data-db-1"},
	}}, kept)
	require.Len(t, svc.deletes, 1)
	assert.True(t, svc.deletes[0].KeepVolumes)
}

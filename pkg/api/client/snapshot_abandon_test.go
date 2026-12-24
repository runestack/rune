package client

import (
	"context"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type abandonSnapshotServer struct {
	generated.SnapshotServiceClient
	canAbandon bool
	err        error
	deletes    []*generated.DeleteSnapshotRequest
}

func (s *abandonSnapshotServer) GetSnapshot(context.Context, *generated.GetSnapshotRequest, ...grpc.CallOption) (*generated.SnapshotResponse, error) {
	return &generated.SnapshotResponse{Snapshot: &generated.Snapshot{Handle: "snap-1"}, CanAbandonStorage: s.canAbandon}, s.err
}

func (s *abandonSnapshotServer) DeleteSnapshot(_ context.Context, req *generated.DeleteSnapshotRequest, _ ...grpc.CallOption) (*generated.Status, error) {
	s.deletes = append(s.deletes, req)
	return &generated.Status{}, nil
}

// An older server would ignore the field and delete the snapshot itself.
func TestAbandonSnapshot(t *testing.T) {
	svc := &abandonSnapshotServer{}
	c := &SnapshotClient{client: &Client{options: &ClientOptions{}}, svc: svc}
	_, err := c.AbandonSnapshot("ns", "nightly")
	require.ErrorContains(t, err, "nothing was deleted: this server is too old")
	svc.err = errors.New("no")
	_, err = c.AbandonSnapshot("ns", "nightly")
	require.Error(t, err)
	require.Empty(t, svc.deletes)

	svc.canAbandon, svc.err = true, nil
	snap, err := c.AbandonSnapshot("ns", "nightly")
	require.NoError(t, err)
	require.Equal(t, "snap-1", snap.Handle)
	require.True(t, svc.deletes[0].AbandonStorage)
	require.NoError(t, c.DeleteSnapshot("ns", "nightly"))
	require.False(t, svc.deletes[1].AbandonStorage)
}

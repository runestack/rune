package service

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// lastRow records a volume as it was when it was deleted, which is what the
// volume controller acts on.
type lastRow struct {
	store.Store
	row    *types.Volume
	before func()
}

func (s *lastRow) DeleteFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, check func() error, opts ...store.UpdateOption) error {
	if s.before != nil {
		s.before()
	}
	var v types.Volume
	if err := s.Get(ctx, rt, ns, name, &v); err != nil {
		return err
	}
	err := s.Store.DeleteFunc(ctx, rt, ns, name, target, check, opts...)
	if err == nil {
		s.row = &v
	}
	return err
}

func keptVolumeFixture(t *testing.T, own types.ReclaimPolicy, kept bool) (*VolumeService, *lastRow) {
	t.Helper()
	return keptVolumeOf(t, types.InstanceStatusStopped, own, kept)
}

// keptVolumeOf is keptVolumeFixture with an instance in status that has the volume.
func keptVolumeOf(t *testing.T, instance types.InstanceStatus, own types.ReclaimPolicy, kept bool) (*VolumeService, *lastRow) {
	t.Helper()
	svc := deleteFixture(t, instance)
	var v types.Volume
	require.NoError(t, svc.store.UpdateFunc(context.Background(), types.ResourceTypeVolume, "ns", "data", &v, func() error {
		v.ReclaimPolicy = own
		if kept {
			v.Keep(time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC))
		}
		return nil
	}))
	rec := &lastRow{Store: svc.store}
	svc.store = rec
	return svc, rec
}

func TestDeleteVolume_Kept(t *testing.T) {
	const del, retain = types.ReclaimPolicyDelete, types.ReclaimPolicyRetain
	for name, tc := range map[string]struct {
		own    types.ReclaimPolicy
		kept   bool
		req    *generated.DeleteVolumeRequest
		refuse string
		want   types.ReclaimPolicy // of the deleted row, so what happens to the storage
	}{
		"an older CLI":                    {own: del, kept: true, refuse: "kept on purpose since 2026-01-02 03:04 UTC, and deleting it destroys its storage"},
		"an older CLI, forced":            {own: del, kept: true, req: &generated.DeleteVolumeRequest{Force: true}, refuse: "destroys its storage"},
		"an older CLI, own policy retain": {own: retain, kept: true, refuse: "deleting it leaves its storage without a record"},
		"confirmed":                       {own: del, kept: true, req: &generated.DeleteVolumeRequest{ConfirmKept: true}, want: del},
		"confirmed, own policy retain":    {own: retain, kept: true, req: &generated.DeleteVolumeRequest{ConfirmKept: true}, want: retain},
		"confirmed and forced":            {own: del, kept: true, req: &generated.DeleteVolumeRequest{ConfirmKept: true, Force: true}, want: del},
		"storage left":                    {own: del, kept: true, req: &generated.DeleteVolumeRequest{AbandonStorage: true}, want: retain},
		"storage left, confirmed":         {own: del, kept: true, req: &generated.DeleteVolumeRequest{AbandonStorage: true, ConfirmKept: true}, want: retain},
		"storage left, forced":            {own: del, kept: true, req: &generated.DeleteVolumeRequest{AbandonStorage: true, Force: true}, want: retain},
		"not kept":                        {own: del, want: del},
		"not kept, forced":                {own: del, req: &generated.DeleteVolumeRequest{Force: true}, want: del},
		"not kept, storage left":          {own: del, req: &generated.DeleteVolumeRequest{AbandonStorage: true}, want: retain},
		"not kept, forced, storage left":  {own: del, req: &generated.DeleteVolumeRequest{AbandonStorage: true, Force: true}, want: retain},
	} {
		t.Run(name, func(t *testing.T) {
			svc, rec := keptVolumeFixture(t, tc.own, tc.kept)
			before, _ := storedDeleteFixture(t, svc)
			req := &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns", Force: tc.req.GetForce(), ConfirmKept: tc.req.GetConfirmKept(), AbandonStorage: tc.req.GetAbandonStorage()}
			_, err := svc.DeleteVolume(context.Background(), req)
			if tc.refuse != "" {
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				require.ErrorContains(t, err, tc.refuse)
				after, ok := storedDeleteFixture(t, svc)
				require.True(t, ok)
				require.Equal(t, before, after)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, rec.row.ReclaimPolicy)
			_, ok := storedDeleteFixture(t, svc)
			require.False(t, ok)
		})
	}
}

// Someone runs --keep-volumes between the check and the delete.
func TestDeleteVolume_KeptMeanwhile(t *testing.T) {
	for _, force := range []bool{false, true} {
		svc, rec := keptVolumeFixture(t, types.ReclaimPolicyDelete, false)
		rec.before = func() {
			_, err := svc.repo.Keep(context.Background(), "ns", "data", false)
			require.NoError(t, err)
		}
		_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns", Force: force})
		require.Equal(t, codes.Aborted, status.Code(err))
		v, ok := storedDeleteFixture(t, svc)
		require.True(t, ok)
		require.NotNil(t, v.Kept)
		require.Equal(t, types.VolumeStatusAvailable, v.Status, "it can be used again")
	}
}

func TestVolumeService_ShowsAndCarriesTheMark(t *testing.T) {
	ctx := context.Background()
	svc, _ := keptVolumeFixture(t, types.ReclaimPolicyDelete, true)
	want := &generated.VolumeKept{Since: "2026-01-02T03:04:00Z", ReclaimPolicy: "delete"}
	got, err := svc.GetVolume(ctx, &generated.GetVolumeRequest{Name: "data", Namespace: "ns"})
	require.NoError(t, err)
	require.True(t, got.CanAbandonStorage)
	require.Equal(t, want.String(), got.Volume.Kept.String())
	require.Equal(t, "retain", got.Volume.ReclaimPolicy)
	list, err := svc.ListVolumes(ctx, &generated.ListVolumesRequest{Namespace: "ns"})
	require.NoError(t, err)
	require.Equal(t, want.String(), list.Volumes[0].Kept.String())
	require.True(t, volumeToProto(&types.Volume{Kept: &types.VolumeKept{Leftover: true}}).Kept.Leftover)
	require.True(t, volumeToProto(&types.Volume{Kept: &types.VolumeKept{Found: true}}).Kept.Found)
	require.True(t, volumeToProto(&types.Volume{Kept: &types.VolumeKept{Needed: true}}).Kept.Needed)

	// What was read can be written back, and no write ends the mark.
	got.Volume.Size = "2Gi"
	_, err = svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: got.Volume})
	require.NoError(t, err)
	v, _ := storedDeleteFixture(t, svc)
	require.Equal(t, "2Gi", v.Size)
	require.Equal(t, types.ReclaimPolicyDelete, v.Kept.ReclaimPolicy)
	got.Volume.Kept, got.Volume.ReclaimPolicy = nil, "delete"
	_, err = svc.UpdateVolume(ctx, &generated.UpdateVolumeRequest{Volume: got.Volume})
	require.NoError(t, err)
	v, _ = storedDeleteFixture(t, svc)
	require.NotNil(t, v.Kept)
	require.Equal(t, types.ReclaimPolicyRetain, v.ReclaimPolicy)

	_, err = svc.CreateVolume(ctx, &generated.CreateVolumeRequest{Volume: &generated.Volume{
		Name: "new", Namespace: "ns", StorageClassName: "local", Size: "1Gi", AccessMode: "ReadWriteOnce", Kept: want}})
	require.NoError(t, err)
	created, err := svc.repo.Get(ctx, "ns", "new")
	require.NoError(t, err)
	require.Nil(t, created.Kept, "a client can't set it")
}

// Stopping the instance wouldn't help, so that isn't what to say first.
func TestDeleteVolume_KeptAndInUse(t *testing.T) {
	svc, _ := keptVolumeOf(t, types.InstanceStatusRunning, types.ReclaimPolicyDelete, true)
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns"})
	require.ErrorContains(t, err, "kept on purpose")
	_, err = svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns", ConfirmKept: true})
	require.ErrorContains(t, err, "in use by instance")
	v, ok := storedDeleteFixture(t, svc)
	require.True(t, ok)
	require.NotNil(t, v.Kept)
}

// Something gives the volume a policy that destroys the storage, between the two
// writes of a forced delete.
func TestDeleteVolume_AbandonStorageOrNothing(t *testing.T) {
	svc, rec := keptVolumeFixture(t, types.ReclaimPolicyDelete, true)
	rec.before = func() {
		_, err := svc.repo.EndKeep(context.Background(), "ns", "data", func(*types.Volume) bool { return true })
		require.NoError(t, err)
	}
	_, err := svc.DeleteVolume(context.Background(), &generated.DeleteVolumeRequest{Name: "data", Namespace: "ns", Force: true, AbandonStorage: true})
	require.Equal(t, codes.Aborted, status.Code(err))
	_, ok := storedDeleteFixture(t, svc)
	require.True(t, ok)
}

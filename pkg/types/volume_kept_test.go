package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVolumeKeep(t *testing.T) {
	at := time.Date(2026, 12, 17, 9, 30, 0, 0, time.FixedZone("", 3600))
	v := &Volume{ReclaimPolicy: ReclaimPolicyDelete, Status: VolumeStatusBound}
	require.True(t, v.Keep(at))
	require.Equal(t, &Volume{ReclaimPolicy: ReclaimPolicyRetain, Status: VolumeStatusBound, UpdatedAt: at,
		Kept: &VolumeKept{Since: at, ReclaimPolicy: ReclaimPolicyDelete}}, v)
	require.Equal(t, "2026-12-17 08:30 UTC", v.Kept.SinceText())
	require.Equal(t, ReclaimPolicyDelete, v.OwnReclaimPolicy())

	require.False(t, v.Keep(at.Add(time.Hour)), "it is kept since the first time")
	require.Equal(t, at, v.Kept.Since)
	require.Equal(t, ReclaimPolicyDelete, v.Kept.ReclaimPolicy)

	v.EndKeep()
	require.Nil(t, v.Kept)
	require.Equal(t, ReclaimPolicyDelete, v.ReclaimPolicy)
	v.EndKeep()
	require.Equal(t, ReclaimPolicyDelete, v.OwnReclaimPolicy())
}

// A Released volume is about to be deleted, and refuses to be used.
func TestVolumeKeepStopsADelete(t *testing.T) {
	for handle, want := range map[string]VolumeStatus{"/v": VolumeStatusAvailable, "": VolumeStatusPending} {
		v := &Volume{Handle: handle, Status: VolumeStatusReleased, StatusReason: "Deleting", Message: "being deleted"}
		require.True(t, v.Keep(time.Now()))
		require.Equal(t, want, v.Status)
		require.Empty(t, v.StatusReason+v.Message)
	}
}

func TestCarryVolumeKept(t *testing.T) {
	kept := func(p ReclaimPolicy) *Volume {
		return &Volume{ReclaimPolicy: ReclaimPolicyRetain, Kept: &VolumeKept{Since: time.Unix(1, 0), ReclaimPolicy: p}}
	}
	forged := &VolumeKept{Since: time.Unix(9, 0), ReclaimPolicy: "forged"}
	for name, tc := range map[string]struct {
		stored, in *Volume
		policy     ReclaimPolicy
	}{
		"the policy from a file":       {kept(ReclaimPolicyDelete), &Volume{ReclaimPolicy: ReclaimPolicyRetain}, ReclaimPolicyRetain},
		"no policy in the file":        {kept(ReclaimPolicyDelete), &Volume{}, ""},
		"read, and written back":       {kept(ReclaimPolicyDelete), kept(ReclaimPolicyDelete), ReclaimPolicyDelete},
		"read, and given a new policy": {kept(ReclaimPolicyRetain), &Volume{ReclaimPolicy: ReclaimPolicyDelete, Kept: forged}, ReclaimPolicyDelete},
	} {
		t.Run(name, func(t *testing.T) {
			for range 2 { // the API carries it, and then the repository
				CarryVolumeKept(tc.stored, tc.in)
				require.Equal(t, kept(tc.policy), tc.in)
			}
		})
	}

	left := kept(ReclaimPolicyRetain)
	left.Kept.Leftover, left.Kept.Needed, left.Kept.Found = true, true, true
	v := &Volume{}
	CarryVolumeKept(left, v)
	require.True(t, v.Kept.Leftover && v.Kept.Needed && v.Kept.Found)

	require.True(t, left.Keep(time.Now()), "someone chooses to keep it now")
	require.Equal(t, kept(ReclaimPolicyRetain).Kept, left.Kept)
	require.False(t, left.Keep(time.Now()))

	v = &Volume{ReclaimPolicy: ReclaimPolicyRetain, Kept: forged}
	CarryVolumeKept(&Volume{}, v)
	require.Equal(t, &Volume{ReclaimPolicy: "forged"}, v, "a write can't set the mark")
}

func TestMountedVolumes(t *testing.T) {
	tmpl := &VolumeClaimTemplate{Size: "1Gi"}
	s := &Service{Name: "db", Namespace: "a", Scale: 2, Volumes: []VolumeMount{
		{Name: "data", ClaimTemplate: tmpl}, {Name: "x", Claim: &VolumeClaim{Name: "shared"}}, {Name: "y", Claim: &VolumeClaim{Name: "b/other"}}, {Name: "tmp"},
	}}
	ref := func(namespace, name string) OwnerRef {
		return OwnerRef{ResourceType: ResourceTypeVolume, Namespace: namespace, Name: name}
	}
	claimed, made := s.MountedVolumes()
	require.Equal(t, []OwnerRef{ref("a", "shared"), ref("b", "other")}, claimed)
	require.Equal(t, []OwnerRef{ref("a", "data-db-0"), ref("a", "data-db-1")}, made)
	require.Same(t, tmpl, s.TemplateFor("data-db-1"))
	for _, other := range []string{"data-db-2", "data-db--1", "data-db-+1", "data-db-01", "data-db-", "data-db", "data-d-0", "x-db-0", "shared", "tmp-db-0"} {
		require.Nil(t, s.TemplateFor(other), other)
		require.Equal(t, other == "data-db-2", s.TemplateAtAnyScale(other) != nil, other)
	}
	s.Scale = 0
	claimed, made = s.MountedVolumes()
	require.Equal(t, []OwnerRef{ref("a", "shared"), ref("b", "other")}, claimed, "a paused service still needs what it claims")
	require.Empty(t, made)
	require.Nil(t, s.TemplateFor("data-db-0"))
	require.Same(t, tmpl, s.TemplateAtAnyScale("data-db-0"))
}

func TestVolumeTakeRetain(t *testing.T) {
	for _, own := range []ReclaimPolicy{ReclaimPolicyRetain, ReclaimPolicyDelete} {
		for _, tmpl := range []*VolumeClaimTemplate{nil, {}, {ReclaimPolicy: ReclaimPolicyRetain}, {ReclaimPolicy: ReclaimPolicyDelete}} {
			want := own
			if tmpl != nil && tmpl.ReclaimPolicy != ReclaimPolicyDelete {
				want = ReclaimPolicyRetain
			}
			v := &Volume{ReclaimPolicy: own}
			v.TakeRetain(tmpl)
			require.Equal(t, &Volume{ReclaimPolicy: want}, v)
			v = &Volume{ReclaimPolicy: own}
			v.Keep(time.Now())
			v.TakeRetain(tmpl)
			v.EndKeep()
			require.Equal(t, want, v.ReclaimPolicy)
		}
	}
}

func TestVolumeKeptText(t *testing.T) {
	v := &Volume{Size: "10Gi", Kept: &VolumeKept{Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
	require.Equal(t, "10Gi, kept on purpose since 2026-01-02 03:04 UTC", v.KeptText())
	v.Size, v.Kept.Leftover = "", true
	require.Equal(t, "kept since 2026-01-02 03:04 UTC, as it has data from before", v.KeptText())
}

func TestVolumeMadeBy(t *testing.T) {
	v := &Volume{OwnerService: "a/db"}
	require.True(t, v.MadeBy("a/db"))
	require.False(t, v.MadeBy("a/web"))
	v.OwnedBy = &OwnedBy{Release: "app"}
	require.False(t, v.MadeBy("a/db"), "it goes with the release")
}

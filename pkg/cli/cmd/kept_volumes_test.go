package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

type fakeVolumeDeleter struct {
	volume *types.Volume
	getErr error
	delErr error
	opts   *client.DeleteVolumeOptions
}

func (f *fakeVolumeDeleter) GetVolume(string, string) (*types.Volume, error) {
	return f.volume, f.getErr
}

func (f *fakeVolumeDeleter) DeleteVolume(_, _ string, opts client.DeleteVolumeOptions) error {
	f.opts = &opts
	return f.delErr
}

func testKeptVolume(own types.ReclaimPolicy, handle string) *types.Volume {
	return &types.Volume{Name: "data", Namespace: "default", Handle: handle, StorageClassName: "fast", ReclaimPolicy: types.ReclaimPolicyRetain,
		Kept: &types.VolumeKept{Since: time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC), ReclaimPolicy: own}}
}

func TestDeleteVolume_AsksForAKeptOne(t *testing.T) {
	const why = "Volume default/data is kept on purpose since 2026-01-02 03:04 UTC."
	plain := &types.Volume{Name: "data", Namespace: "default", Handle: "vol-1", ReclaimPolicy: types.ReclaimPolicyDelete}
	kept := testKeptVolume(types.ReclaimPolicyDelete, "vol-1")
	for name, tc := range map[string]struct {
		volume   *types.Volume
		getErr   error
		o        volumeDeleteOptions
		in       string
		terminal bool
		sent     *client.DeleteVolumeOptions
		errText  string
		out      []string
	}{
		"not kept":          {volume: plain, sent: &client.DeleteVolumeOptions{}, out: []string{"Volume default/data deleted"}},
		"yes":               {volume: kept, in: "y\n", terminal: true, sent: &client.DeleteVolumeOptions{ConfirmKept: true}, out: []string{why, "destroys its storage, with all data: vol-1", "Delete it? (y/N)", "deleted"}},
		"no":                {volume: kept, in: "\n", terminal: true, out: []string{why, "Deletion cancelled."}},
		"input ends":        {volume: kept, terminal: true, out: []string{"Deletion cancelled."}},
		"no terminal":       {volume: kept, in: "y\n", errText: "nothing was deleted. To confirm without a terminal, run 'rune volume delete data -n default --yes'", out: []string{why}},
		"--force isn't yes": {volume: kept, o: volumeDeleteOptions{force: true}, errText: "nothing was deleted", out: []string{why}},
		"--yes":             {volume: kept, o: volumeDeleteOptions{yes: true}, sent: &client.DeleteVolumeOptions{ConfirmKept: true}, out: []string{why, "destroys its storage"}},
		"its storage stays": {volume: testKeptVolume(types.ReclaimPolicyRetain, "vol-1"), o: volumeDeleteOptions{yes: true}, sent: &client.DeleteVolumeOptions{ConfirmKept: true}, out: []string{"leaves its storage, but Rune no longer knows about it: vol-1"}},
		"without storage":   {volume: testKeptVolume(types.ReclaimPolicyDelete, ""), o: volumeDeleteOptions{yes: true}, sent: &client.DeleteVolumeOptions{ConfirmKept: true}, out: []string{"no storage on record"}},
		"abandoned":         {volume: kept, o: volumeDeleteOptions{abandonStorage: true}, sent: &client.DeleteVolumeOptions{AbandonStorage: true}, out: []string{"deleted", "Its storage is still there: vol-1 (storage class fast)"}},
		// The server refuses if it is kept.
		"can't be read":        {getErr: errors.New("denied"), sent: &client.DeleteVolumeOptions{}, out: []string{"deleted"}},
		"can't be read, --yes": {getErr: errors.New("denied"), o: volumeDeleteOptions{yes: true}, sent: &client.DeleteVolumeOptions{ConfirmKept: true}, out: []string{"deleted"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeVolumeDeleter{volume: tc.volume, getErr: tc.getErr}
			var err error
			out := captureStdout(t, func() { err = deleteVolume(f, "default", "data", tc.o, strings.NewReader(tc.in), tc.terminal) })
			if tc.errText != "" {
				require.ErrorContains(t, err, tc.errText)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.sent, f.opts)
			for _, want := range tc.out {
				require.Contains(t, out, want)
			}
			if tc.sent == nil {
				require.NotContains(t, out, "data deleted")
			}
		})
	}

	f := &fakeVolumeDeleter{volume: kept, delErr: errors.New("refused")}
	out := captureStdout(t, func() {
		require.ErrorContains(t, deleteVolume(f, "default", "data", volumeDeleteOptions{abandonStorage: true}, nil, false), "refused")
	})
	require.Empty(t, out)
}

func TestKeptVolumesAreShown(t *testing.T) {
	kept, plain := testKeptVolume(types.ReclaimPolicyDelete, "v"), &types.Volume{Name: "other", Namespace: "default"}
	table := func(all bool, vols ...*types.Volume) string {
		var buf bytes.Buffer
		rt := NewResourceTable()
		rt.AllNamespaces = all
		rt.tableRenderer = rt.tableRenderer.WithWriter(&buf)
		require.NoError(t, rt.RenderVolumes(vols))
		return buf.String()
	}
	for _, all := range []bool{false, true} {
		out := table(all, kept, plain)
		require.Contains(t, out, "KEPT SINCE")
		require.Contains(t, out, "2026-01-02 03:04 UTC")
		require.NotContains(t, table(all, plain), "KEPT")
	}
	require.Contains(t, captureStdout(t, func() { require.NoError(t, renderVolume(kept, "")) }), "on purpose since 2026-01-02 03:04 UTC; reclaimPolicy without that: delete")
	require.NotContains(t, captureStdout(t, func() { require.NoError(t, renderVolume(plain, "")) }), "Kept")
	require.Contains(t, captureStdout(t, func() { require.NoError(t, renderVolume(kept, "json")) }), `"since": "2026-01-02T03:04:00Z"`)

	var buf bytes.Buffer
	printKeptVolumes(&buf, []*types.Volume{kept}, false)
	require.Contains(t, buf.String(), "\n  - default/data (kept since 2026-01-02 03:04 UTC)\n")
	require.NotContains(t, buf.String(), "No cast ends that")
	buf.Reset()
	found := testKeptVolume(types.ReclaimPolicyDelete, "f")
	found.Name, found.Kept.Leftover, found.Kept.Found = "found", true, true
	printKeptVolumes(&buf, []*types.Volume{found}, false)
	require.Contains(t, buf.String(), "No cast ends that")
	require.Contains(t, buf.String(), "\n  - default/found (kept since")
	require.NotContains(t, buf.String(), "until a cast")
	buf.Reset()
	printKeptVolumes(&buf, nil, true)
	require.Equal(t, "It had no volumes to keep.\n", buf.String())
	buf.Reset()
	printKeptVolumes(&buf, nil, false)
	require.Empty(t, buf.String())
}

func TestPrintKeptMounts(t *testing.T) {
	svc := &types.Service{Name: "db", Namespace: "default", Scale: 2, Volumes: []types.VolumeMount{
		{Name: "data", ClaimTemplate: &types.VolumeClaimTemplate{}}, {Name: "x", Claim: &types.VolumeClaim{Name: "b/shared"}}, {Name: "y", Claim: &types.VolumeClaim{Name: "secret/z"}}}}
	vol := func(name, ns string, kept bool) *types.Volume {
		v := testKeptVolume(types.ReclaimPolicyDelete, "")
		v.Name, v.Namespace = name, ns
		if !kept {
			v.Kept = nil
		}
		return v
	}
	var buf bytes.Buffer
	printKeptMounts(&buf, svc, func(namespace string) ([]*types.Volume, error) {
		switch namespace {
		case "default":
			return []*types.Volume{vol("data-db-0", "default", false), vol("data-db-1", "default", true), vol("data-db-2", "default", true)}, nil
		case "b":
			return []*types.Volume{vol("data-db-0", "b", true), vol("shared", "b", true)}, nil
		}
		return nil, errors.New("denied")
	})
	require.Equal(t, 2, strings.Count(buf.String(), "\n"))
	require.Contains(t, buf.String(), "b/shared")
	require.Contains(t, buf.String(), "uses volume default/data-db-1, which stays as it is: kept on purpose since 2026-01-02 03:04 UTC")
}

// What was shown before asking isn't repeated after the apply.
func TestPlanNotesOnce(t *testing.T) {
	change := func(notes ...string) *client.Plan {
		return planWith(client.PlannedChange{ResourceType: "service", Namespace: "default", Name: "web", Action: "create", Notes: notes})
	}
	var buf bytes.Buffer
	renderPlanBlock(&buf, "app", "default", 0, change("uses kept volumes"))
	require.Contains(t, buf.String(), "service default/web: uses kept volumes")
	after := change("uses kept volumes", "new")
	require.Equal(t, change("new"), withoutNotes(after, change("uses kept volumes")))
	require.Equal(t, change("uses kept volumes", "new"), after)
	require.Equal(t, after, withoutNotes(after, nil))
	require.Nil(t, withoutNotes(nil, after))
}

func TestRenderRelease_NamesWhatIsLeft(t *testing.T) {
	old := types.OwnerRef{ResourceType: types.ResourceTypeConfigmap, Namespace: "default", Name: "old"}
	stray := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "stray"}
	rel := &types.Release{Name: "app", Namespace: "default", PendingPrune: []types.OwnerRef{old}}
	var buf bytes.Buffer
	require.NoError(t, renderRelease(&buf, rel, []types.OwnerRef{stray}, ""))
	require.Regexp(t, `(?s)Waiting to be pruned.*configmap +default/old\n.*no cast or delete of it will remove them.*volume +default/stray\n`, buf.String())
	buf.Reset()
	var got struct{ PendingPrune, Strays []types.OwnerRef }
	require.NoError(t, json.Unmarshal([]byte(captureStdout(t, func() {
		require.NoError(t, renderRelease(&buf, rel, []types.OwnerRef{stray}, "json"))
	})), &got))
	require.Equal(t, []types.OwnerRef{old}, got.PendingPrune)
	require.Equal(t, []types.OwnerRef{stray}, got.Strays)
	buf.Reset()
	require.NoError(t, renderRelease(&buf, &types.Release{Name: "app"}, nil, ""))
	require.NotContains(t, buf.String(), "prune")
	require.NotContains(t, buf.String(), "Marked")
}

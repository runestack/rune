package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func planWith(changes ...client.PlannedChange) *client.Plan {
	p := &client.Plan{Release: "app", Namespace: "default", Applyable: true}
	for _, c := range changes {
		if c.Conflict != "" {
			p.Applyable = false
		}
		p.Changes = append(p.Changes, c)
	}
	return p
}

func ch(action, rt, name string) client.PlannedChange {
	return client.PlannedChange{Action: action, ResourceType: rt, Namespace: "default", Name: name}
}

func TestPlanHasPrune(t *testing.T) {
	require.False(t, planHasPrune(planWith(ch("create", "service", "web"))))
	require.True(t, planHasPrune(planWith(ch("create", "service", "web"), ch("prune", "configmap", "old"))))
}

func TestPlanHasConfirmable(t *testing.T) {
	// Pure create/update needs no confirm.
	require.False(t, planHasConfirmable(planWith(ch("create", "service", "web"), ch("update", "service", "api"))))
	// Prune or adopt requires confirm.
	require.True(t, planHasConfirmable(planWith(ch("prune", "configmap", "old"))))
	require.True(t, planHasConfirmable(planWith(ch("adopt", "secret", "creds"))))
}

// Once such a cast is deployed, deleting the release can destroy the data again.
func TestConfirmApply_AsksAboutKeptVolumes(t *testing.T) {
	uses := ch("create", "service", "db")
	uses.EndsKeep = []types.OwnerRef{{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data-db-0"}}
	plan := planWith(ch("create", "service", "web"), uses)
	for _, detach := range []bool{false, true} {
		_, err := confirmApply(plan, &castOptions{detach: detach})
		require.ErrorContains(t, err, "uses volumes that were kept")
		ok, err := confirmApply(plan, &castOptions{detach: detach, yes: true})
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.Equal(t, []string{"default/data-db-0"}, buildCastJSON("app", "default", true, plan, nil).Plan[1].EndsKeep)
}

func TestConfirmApply_AutoSkips(t *testing.T) {
	// --yes always skips.
	ok, err := confirmApply(planWith(ch("prune", "configmap", "old")), &castOptions{yes: true})
	require.NoError(t, err)
	require.True(t, ok)

	// detach implicitly skips (and is separately guarded against prune).
	ok, err = confirmApply(planWith(ch("create", "service", "web")), &castOptions{detach: true})
	require.NoError(t, err)
	require.True(t, ok)

	// Pure create/update needs no confirm even without --yes.
	ok, err = confirmApply(planWith(ch("create", "service", "web")), &castOptions{})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestRenderPlanBlock_FlagsPruneDestructive(t *testing.T) {
	var buf bytes.Buffer
	plan := planWith(
		ch("create", "service", "query-api"),
		ch("update", "service", "ingester"),
		ch("prune", "configmap", "old-settings"),
	)
	destructive := renderPlanBlock(&buf, "runesight", "observability", 3, plan)
	out := buf.String()

	require.True(t, destructive, "a plan with a prune must report destructive")
	require.Contains(t, out, "Release")
	require.Contains(t, out, "runesight")
	require.Contains(t, out, "revision 3")
	require.Contains(t, out, "create")
	require.Contains(t, out, "update")
	require.Contains(t, out, "prune")
	require.Contains(t, out, "destructive")
}

func TestRenderPlanBlock_NoPrune_NotDestructive(t *testing.T) {
	var buf bytes.Buffer
	plan := planWith(ch("create", "service", "web"))
	destructive := renderPlanBlock(&buf, "app", "default", 1, plan)
	require.False(t, destructive)
}

func TestRenderPlanBlock_SurfacesConflicts(t *testing.T) {
	var buf bytes.Buffer
	conflict := ch("adopt", "secret", "creds")
	conflict.Conflict = "resource is owned by release \"other\"; pass --adopt to take ownership"
	plan := planWith(conflict)
	renderPlanBlock(&buf, "app", "default", 2, plan)
	out := buf.String()
	require.Contains(t, out, "conflict")
	require.Contains(t, out, "--adopt")
}

// --adopt doesn't help there.
func TestRenderPlanBlock_AVolumeInUse(t *testing.T) {
	var buf bytes.Buffer
	used := ch("prune", "volume", "data")
	used.Conflict = "service default/web still uses it"
	plan := planWith(ch("update", "service", "web"), used)
	renderPlanBlock(&buf, "app", "default", 2, plan)
	require.Contains(t, buf.String(), "volume/data: service default/web still uses it")
	require.NotContains(t, buf.String(), "take ownership")
	require.EqualError(t, usedVolumeError(plan, true), "the cast would drop a volume that is still needed: "+used.Namespace+"/data")
	require.EqualError(t, usedVolumeError(plan, false), "the cast would drop a volume that is still needed: "+used.Namespace+"/data: service default/web still uses it")
	require.ErrorIs(t, usedVolumeError(plan, false), release.ErrVolumeInUse)
	require.ErrorIs(t, approveRollback(io.Discard, "app", "default", plan, nil, &castOptions{}, true), release.ErrVolumeInUse)

	require.NoError(t, usedVolumeError(planWith(ch("prune", "volume", "data")), true))
	adopt := ch("adopt", "volume", "data")
	adopt.Conflict = "owned"
	require.NoError(t, usedVolumeError(planWith(adopt), true))

	buf.Reset()
	renderPlanBlock(&buf, "app", "default", 2, planWith(used, adopt))
	require.Contains(t, buf.String(), "take ownership", "it helps with the other one")
}

func TestBuildCastJSON_CountsAndResult(t *testing.T) {
	plan := planWith(
		ch("create", "service", "web"),
		ch("create", "volume", "data"),
		ch("prune", "configmap", "old"),
	)
	res := &castReleaseResult{
		Revision: 4,
		Status:   "deployed",
		Owns:     []castJSONResource{{ResourceType: "service", Namespace: "default", Name: "web"}},
	}
	out := buildCastJSON("app", "default", false, plan, res)
	require.Equal(t, "app", out.Release)
	require.Equal(t, 2, out.Counts["create"])
	require.Equal(t, 1, out.Counts["prune"])
	require.Equal(t, 4, out.Revision)
	require.Equal(t, "deployed", out.Status)
	require.Len(t, out.Owns, 1)
	require.False(t, out.DryRun)
}

func TestStorageClassDisplaySuffix(t *testing.T) {
	var buf bytes.Buffer
	plan := planWith(ch("reference", "storage_class", "fast"))
	renderPlanBlock(&buf, "app", "default", 1, plan)
	// storage_class renders as "storageclass" in the plan block.
	require.Contains(t, strings.ToLower(buf.String()), "storageclass/fast")
}

func TestPrintPlanNotes(t *testing.T) {
	var none bytes.Buffer
	printPlanNotes(&none, planWith(client.PlannedChange{ResourceType: "service", Name: "web", Action: "update"}))
	require.Empty(t, none.String(), "no notes, no output")

	var buf bytes.Buffer
	printPlanNotes(&buf, planWith(client.PlannedChange{
		ResourceType: "service", Name: "web", Action: "update",
		Notes: []string{"labels: running instances pick this up when they are next replaced (e.g. rune restart)"},
	}))
	require.Contains(t, buf.String(), "service/web: labels: running instances pick this up")

	out := buildCastJSON("app", "default", false, planWith(client.PlannedChange{
		ResourceType: "service", Name: "web", Action: "update", Notes: []string{"n"},
	}), nil)
	require.Equal(t, []string{"n"}, out.Plan[0].Notes)
}

func TestAgreedTo(t *testing.T) {
	plan := planWith(ch("create", "service", "web"))
	check := func(opts castOptions, anyPlan, endKeep bool) {
		t.Helper()
		expected, agreed := agreedTo(plan, &opts)
		require.Equal(t, anyPlan, expected == nil)
		require.Equal(t, endKeep, agreed)
	}
	check(castOptions{}, false, false)
	check(castOptions{yes: true}, true, true)
	check(castOptions{detach: true}, true, false)
	plan.Changes[0].EndsKeep = []types.OwnerRef{{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data-web-0"}}
	check(castOptions{detach: true}, false, false) // it was asked about these volumes
	check(castOptions{detach: true, yes: true}, true, true)
}

func TestRenderPlanBlock_NamesWhoAnAdoptedResourceIsTakenFrom(t *testing.T) {
	change := ch("adopt", "configmap", "shared")
	change.Owner = "prod/other"
	var out bytes.Buffer
	renderPlanBlock(&out, "app", "default", 0, planWith(change))
	require.Contains(t, out.String(), "configmap/shared from release prod/other")
}

func TestCastRefusal(t *testing.T) {
	used, foreign := ch("prune", "volume", "data"), ch("adopt", "configmap", "shared")
	used.Conflict, foreign.Conflict = "service default/web still uses it", "owned by release prod/other"
	conflict := func(c client.PlannedChange) *client.Plan {
		p := planWith(c)
		p.Applyable = false
		return p
	}
	moved := ch("prune", "volume", "data")
	moved.Namespace = "live"
	created := ch("create", "volume", "data")
	created.Namespace = "prod"
	for name, tc := range map[string]struct {
		plan *client.Plan
		opts castOptions
		want string
	}{
		"goes through":              {planWith(ch("create", "service", "web")), castOptions{}, ""},
		"only has to be confirmed":  {planWith(ch("prune", "configmap", "old")), castOptions{}, ""},
		"volume in use":             {conflict(used), castOptions{}, "would drop a volume that is still needed: " + used.Namespace + "/data"},
		"volume in use, as JSON":    {conflict(used), castOptions{outputJSON: true}, "service default/web still uses it"},
		"volume in use, detached":   {conflict(used), castOptions{detach: true}, "still needed"},
		"owned by another release":  {conflict(foreign), castOptions{}, "pass --adopt"},
		"detached, but prunes":      {planWith(ch("prune", "configmap", "old")), castOptions{detach: true}, "--detach is not allowed"},
		"moves a volume":            {planWith(moved, created), castOptions{}, "would move resources to another namespace"},
		"moves a volume, on demand": {planWith(moved, created), castOptions{move: true}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := castRefusal(tc.plan, &tc.opts, "app")
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestWriteDryRunJSON(t *testing.T) {
	plan := &client.Plan{Applyable: true}
	for name, refused := range map[string]error{"goes through": nil, "refused": errors.New("it would move")} {
		t.Run(name, func(t *testing.T) {
			var err error
			printed := captureStdout(t, func() { err = writeDryRunJSON(buildCastJSON("app", "default", true, plan, nil), refused) })
			if err != nil {
				printed += err.Error() + "\n" // as Execute does
			}
			var out castJSONOutput
			require.NoError(t, json.Unmarshal([]byte(printed), &out), printed)
			require.Equal(t, refused == nil, err == nil)
			require.Equal(t, refused == nil, out.Applyable)
			if refused != nil {
				require.Equal(t, refused.Error(), out.Refused)
			}
		})
	}
}

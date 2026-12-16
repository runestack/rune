package cmd

import (
	"bytes"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

var releaseCreated = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// rev returns a revision's records as History lists them, newest first. Its
// contents stand in for the digest.
func rev(number int, status types.ReleaseStatus, contents string) []*types.Release {
	rec := func(s types.ReleaseStatus) *types.Release {
		return &types.Release{Revision: number, Status: s, RenderedDigest: contents, CreatedAt: releaseCreated}
	}
	return []*types.Release{rec(status), rec(types.ReleaseStatusPending)}
}

func history(revs ...[]*types.Release) []*types.Release {
	var out []*types.Release
	for _, r := range revs {
		out = append(out, r...)
	}
	return out
}

func TestPickRollbackTarget(t *testing.T) {
	const ok, failed = types.ReleaseStatusDeployed, types.ReleaseStatusFailed
	uninstalled := append([]*types.Release{{Revision: 1, Status: types.ReleaseStatusUninstalled,
		RenderedDigest: "A", CreatedAt: releaseCreated}}, rev(1, ok, "A")...)

	for name, tc := range map[string]struct {
		history []*types.Release
		to      int
		want    int
		why     string
		err     string
	}{
		"previous":       {history: history(rev(2, ok, "B"), rev(1, ok, "A")), want: 1, why: "the last one deployed before revision 2"},
		"current failed": {history: history(rev(3, failed, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 2},
		"skips a failed one": {
			history: history(rev(4, ok, "D"), rev(3, failed, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 2},
		"after a rollback": {
			history: history(rev(4, ok, "B"), rev(3, ok, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1,
			why: "the last one deployed before revision 2, whose contents revision 4 repeats"},
		"after a rollback to a repeat": {
			history: history(rev(5, ok, "B"), rev(4, ok, "C"), rev(3, ok, "B"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1},
		"after a failed rollback": {
			history: history(rev(4, failed, "B"), rev(3, ok, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1},
		"repeats one that failed": {
			history: history(rev(4, ok, "C"), rev(3, ok, "B"), rev(2, failed, "C"), rev(1, ok, "A")), want: 3},
		"nothing before the restored one": {
			history: history(rev(3, ok, "A"), rev(2, ok, "B"), rev(1, ok, "A")),
			err:     "nothing was deployed before revision 1, whose contents revision 3 repeats"},
		"no digests are not repeats": {history: history(rev(2, ok, ""), rev(1, ok, "")), want: 1},
		"only revision":              {history: rev(1, ok, "A"), err: "nothing was deployed before revision 1"},
		"earlier ones all failed":    {history: history(rev(2, ok, "B"), rev(1, failed, "A")), err: "nothing was deployed"},
		"uninstalled":                {history: uninstalled, err: "pass --to"},
		"uninstalled, explicit":      {history: uninstalled, to: 1, want: 1},
		"explicit":                   {history: history(rev(2, ok, "B"), rev(1, ok, "A")), to: 2, want: 2, why: "chosen with --to"},
		"explicit, failed":           {history: rev(1, failed, "A"), to: 1, want: 1, why: "chosen with --to; it never finished deploying"},
		"explicit, unknown":          {history: rev(1, ok, "A"), to: 7, err: "revision 7 is not in its history"},
		"explicit, negative":         {history: rev(1, ok, "A"), to: -1, err: "revision -1 is not in its history"},
		"no history":                 {err: "no revision history"},
	} {
		t.Run(name, func(t *testing.T) {
			current := &types.Release{Revision: 5, CreatedAt: releaseCreated}
			got, why, err := pickRollbackTarget(releaseRevisions(current, tc.history), tc.to)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got.number)
			if tc.why != "" {
				require.Equal(t, tc.why, why)
			}
		})
	}
}

func TestReleaseRevisions_SkipsAPurgedRelease(t *testing.T) {
	purged := history(rev(3, types.ReleaseStatusDeployed, "old"), rev(1, types.ReleaseStatusDeployed, "old"))
	for _, rec := range purged {
		rec.CreatedAt = releaseCreated.Add(-time.Hour)
	}
	now := rev(1, types.ReleaseStatusFailed, "new")
	current := &types.Release{Revision: 1, CreatedAt: releaseCreated}

	revs := releaseRevisions(current, history(purged[:2], now, purged[2:]))

	require.Len(t, revs, 1)
	require.False(t, revs[0].deployed, "revision 1 deployed only in the purged release")
	require.Same(t, now[0], revs[0].final)
	require.Same(t, now[1], revs[0].intent)
}

func TestRenderedReleaseMatches(t *testing.T) {
	web := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: "default", Name: "web"}
	class := types.OwnerRef{ResourceType: types.ResourceTypeStorageClass, Name: "fast"}
	other := types.OwnerRef{ResourceType: types.ResourceTypeService, Namespace: "prod", Name: "web"}
	rendered := &renderedRelease{digest: "d", resources: []release.DesiredResource{{Ref: web}, {Ref: class}}}

	rec := func(digest string, owns ...types.OwnerRef) *types.Release {
		return &types.Release{RenderedDigest: digest, Owns: owns, References: []types.OwnerRef{class}}
	}
	require.True(t, rendered.matches(rec("d", web)))
	require.False(t, rendered.matches(rec("other", web)), "different text")
	require.False(t, rendered.matches(rec("d", other)), "the same text, landing in another namespace")
	require.False(t, rendered.matches(rec("d", web, other)), "one resource fewer")
}

// Every refusal must tell the operator what to do instead.
func TestRenderRevision_RefusesWithoutAPackageOrDigest(t *testing.T) {
	pkg := types.ReleaseSource{Type: types.RunesetSourceTypePackageArchive, Location: t.TempDir() + "/gone.runeset.tgz"}
	for name, tc := range map[string]struct {
		rec *types.Release
		why string
	}{
		"no digest":       {&types.Release{Source: pkg}, "doesn't record what it deployed"},
		"package is gone": {&types.Release{Source: pkg, RenderedDigest: "d"}, "no longer there"},
		"local files": {&types.Release{RenderedDigest: "d",
			Source: types.ReleaseSource{Type: types.RunesetSourceTypeDirectory, Location: "app"}}, "cast from local files"},
		"no source": {&types.Release{RenderedDigest: "d"}, "unknown source type"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := renderRevision(nil, releaseRevision{number: 1, final: tc.rec, intent: tc.rec}, &castOptions{})
			require.ErrorContains(t, err, tc.why)
			require.ErrorContains(t, err, "cast the old version again with the same --release")
		})
	}
}

func TestApproveRollback(t *testing.T) {
	prune := &client.Plan{Applyable: true, Changes: []client.PlannedChange{
		{Action: "update", ResourceType: "service", Name: "web"},
		{Action: "prune", ResourceType: "volume", Name: "data"},
	}}
	var out bytes.Buffer

	// go test gives no terminal, as in CI.
	err := approveRollback(&out, "app", "default", prune, &castOptions{})
	require.ErrorContains(t, err, "--yes")
	require.Contains(t, out.String(), "volume/data")
	require.NoError(t, approveRollback(&out, "app", "default", prune, &castOptions{yes: true}))

	update := &client.Plan{Applyable: true, Changes: prune.Changes[:1]}
	require.NoError(t, approveRollback(&out, "app", "default", update, &castOptions{}))

	require.ErrorContains(t, approveRollback(&out, "app", "default", &client.Plan{}, &castOptions{yes: true}), "--adopt")
}

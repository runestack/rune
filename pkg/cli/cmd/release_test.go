package cmd

import (
	"path/filepath"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestCancelledMessage(t *testing.T) {
	const ok, failed, gone = types.ReleaseStatusDeployed, types.ReleaseStatusFailed, types.ReleaseStatusUninstalled
	remote := types.ReleaseSource{Type: types.RunesetSourceTypeRemoteArchive, Location: "https://example.com/app.runeset.tgz"}
	from := func(src types.ReleaseSource, recs []*types.Release) []*types.Release {
		for _, rec := range recs {
			rec.Source = src
		}
		return recs
	}
	uninstalled := append([]*types.Release{{Revision: 1, Status: gone, RenderedDigest: "A", CreatedAt: releaseCreated, Source: remote}},
		from(remote, rev(1, ok, "A"))...)
	missing := types.ReleaseSource{Type: types.RunesetSourceTypePackageArchive, Location: filepath.Join(t.TempDir(), "app.runeset.tgz")}
	const (
		stays  = "What it had already applied stays. Cast again"
		again  = stays + "."
		remove = stays + ", or remove the release and everything in it with `rune release delete app -n shop`."
		back2  = stays + ", or go back with `rune release rollback app -n shop --to 2`."
		recast = stays + ", or go back by casting the version of revision 2 again."
	)
	for name, tc := range map[string]struct {
		done    client.CancelledCast
		history []*types.Release
		want    string
	}{
		"nothing changed": {done: client.CancelledCast{Revision: 3, Unrecorded: true}, want: "It had changed nothing yet."},
		"rolled back":     {done: client.CancelledCast{Revision: 3, RolledBack: true}, want: "Its changes were rolled back."},

		"first cast":            {done: client.CancelledCast{Revision: 1}, history: rev(1, failed, "A"), want: remove},
		"only failed ones":      {done: client.CancelledCast{Revision: 2}, history: history(rev(2, failed, "B"), rev(1, failed, "A")), want: remove},
		"history unknown":       {done: client.CancelledCast{Revision: 1}, want: again},
		"start is missing":      {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), rev(2, failed, "B")), want: again},
		"middle is missing":     {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), rev(1, failed, "A")), want: again},
		"gap after a deployed":  {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), from(remote, rev(1, ok, "A"))), want: again},
		"cancelled one missing": {done: client.CancelledCast{Revision: 2}, history: rev(1, failed, "A"), want: again},

		"deployed before":       {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), from(remote, rev(2, ok, "B")), rev(1, ok, "A")), want: back2},
		"failed in between":     {done: client.CancelledCast{Revision: 4}, history: history(rev(4, failed, "D"), rev(3, failed, "C"), from(remote, rev(2, ok, "B"))), want: back2},
		"same contents":         {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "B"), from(remote, rev(2, ok, "B")), from(remote, rev(1, ok, "A"))), want: back2},
		"newer cast since":      {done: client.CancelledCast{Revision: 3}, history: history(rev(4, ok, "D"), rev(3, failed, "C"), from(remote, rev(2, ok, "B"))), want: back2},
		"uninstalled before":    {done: client.CancelledCast{Revision: 2}, history: history(rev(2, failed, "B"), uninstalled), want: again},
		"cast from a directory": {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), from(types.ReleaseSource{Type: types.RunesetSourceTypeDirectory}, rev(2, ok, "B"))), want: recast},
		"package is gone":       {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), from(missing, rev(2, ok, "B"))), want: recast},
		"no digest":             {done: client.CancelledCast{Revision: 3}, history: history(rev(3, failed, "C"), from(remote, rev(2, ok, ""))), want: recast},
	} {
		t.Run(name, func(t *testing.T) {
			got := cancelledMessage("shop", "app", &tc.done, func() []releaseRevision {
				if tc.history == nil {
					return nil
				}
				return releaseRevisions(tc.history[0], tc.history)
			})
			require.Contains(t, got, " of shop/app. "+tc.want)
			require.NotContains(t, got, "--yes")
		})
	}
}

func TestRenderRevision_NothingToGoBackTo(t *testing.T) {
	for want, final := range map[string]types.Release{
		"cast from local files (app)":          {RenderedDigest: "A", Source: types.ReleaseSource{Type: types.RunesetSourceTypeDirectory, Location: "app"}},
		"relative to the directory":            {RenderedDigest: "A", Source: types.ReleaseSource{Type: types.RunesetSourceTypePackageArchive, Location: "gone.tgz"}},
		"doesn't record what it deployed":      {Source: types.ReleaseSource{Type: types.RunesetSourceTypeGitHub}},
		`unknown source type "carrier pigeon"`: {RenderedDigest: "A", Source: types.ReleaseSource{Type: "carrier pigeon"}},
	} {
		_, _, err := renderRevision(nil, releaseRevision{final: &final}, &castOptions{})
		require.ErrorContains(t, err, want)
		require.ErrorContains(t, err, "cast the old version again")
	}
}

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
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

// rollbackOf marks a revision's records as a rollback to another.
func rollbackOf(to int, recs []*types.Release) []*types.Release {
	for _, rec := range recs {
		rec.RollbackOf = to
	}
	return recs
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
		"previous":       {history: history(rev(2, ok, "B"), rev(1, ok, "A")), want: 1, why: "the last different one deployed before revision 2"},
		"current failed": {history: history(rev(3, failed, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 2},
		"skips a failed one": {
			history: history(rev(4, ok, "D"), rev(3, failed, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 2},
		"skips the same contents": {
			history: history(rev(3, ok, "B"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1},
		"after a rollback": {
			history: history(rollbackOf(2, rev(4, ok, "B")), rev(3, ok, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1,
			why: "the last different one deployed before revision 2, which revision 4 restored"},
		"after a rollback to a rollback": {
			history: history(rollbackOf(4, rev(6, ok, "B")), rev(5, ok, "D"), rollbackOf(2, rev(4, ok, "B")),
				rev(3, ok, "C"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1},
		"after a failed rollback": {
			history: history(rollbackOf(2, rev(4, failed, "B")), rev(3, ok, "C"), rev(2, ok, "B"), rev(1, ok, "A")),
			err: "revision 4 was a rollback to revision 2 that hasn't finished.\n" +
				"To try it again, pass --to 2. To go further back, pass --to 1"},
		"after a failed rollback to the first": {
			history: history(rollbackOf(1, rev(3, failed, "A")), rev(2, ok, "B"), rev(1, ok, "A")),
			err:     "pass --to 1. There is nothing further back"},
		"after a failed rollback to one that may be a rollback": {
			history: history(rollbackOf(4, rev(6, failed, "B")), rev(5, ok, "D"), rev(4, ok, "B"), rev(3, ok, "C"),
				rev(2, ok, "B"), rev(1, ok, "A")),
			err: "To try it again, pass --to 4. Otherwise: revision 4 has the same contents as revision 2, " +
				"and isn't recorded as a rollback.\nIf it was one, pass --to 1. If not, pass --to 3"},
		"restored one may be a rollback": {
			history: history(rollbackOf(4, rev(6, ok, "B")), rev(5, ok, "D"), rev(4, ok, "B"), rev(3, ok, "C"),
				rev(2, ok, "B"), rev(1, ok, "A")),
			err: "revision 4 has the same contents as revision 2, and isn't recorded as a rollback.\n" +
				"If it was one, pass --to 1. If not, pass --to 3"},
		"before a rollback": {
			history: history(rev(4, ok, "C"), rollbackOf(1, rev(3, ok, "A")), rev(2, ok, "B"), rev(1, ok, "A")), want: 3},
		"nothing before the restored one": {
			history: history(rollbackOf(1, rev(3, ok, "A")), rev(2, ok, "B"), rev(1, ok, "A")),
			err:     "nothing different was deployed before revision 1, which revision 3 restored"},
		"maybe a rollback": {
			history: history(rev(5, ok, "B"), rev(4, ok, "D"), rev(3, ok, "C"), rev(2, ok, "B"), rev(1, ok, "A")),
			err: "revision 5 has the same contents as revision 2, and isn't recorded as a rollback.\n" +
				"If it was one, pass --to 1. If not, pass --to 4"},
		"maybe a rollback to the first": {
			history: history(rev(3, ok, "A"), rev(2, ok, "B"), rev(1, ok, "A")),
			err:     "If it was one, there is nothing to go back to. If not, pass --to 2"},
		"maybe a rollback, same answer": {
			history: history(rev(4, ok, "B"), rev(3, ok, "B"), rev(2, ok, "B"), rev(1, ok, "A")), want: 1},
		"repeats one that failed": {
			history: history(rev(4, ok, "C"), rev(3, ok, "B"), rev(2, failed, "C"), rev(1, ok, "A")), want: 3},
		"no digests are not repeats": {history: history(rev(2, ok, ""), rev(1, ok, "")), want: 1},
		"only revision":              {history: rev(1, ok, "A"), err: "nothing different was deployed before revision 1"},
		"earlier ones all failed":    {history: history(rev(2, ok, "B"), rev(1, failed, "A")), err: "nothing different was deployed"},
		"uninstalled":                {history: uninstalled, err: "pass --to"},
		"uninstalled, explicit":      {history: uninstalled, to: 1, want: 1},
		"explicit":                   {history: history(rev(2, ok, "B"), rev(1, ok, "A")), to: 2, want: 2, why: "chosen with --to"},
		"explicit, failed":           {history: rev(1, failed, "A"), to: 1, want: 1, why: "chosen with --to; it never finished deploying"},
		"explicit, unknown":          {history: rev(1, ok, "A"), to: 7, err: "revision 7 is not in its history"},
		"explicit, negative":         {history: rev(1, ok, "A"), to: -1, err: "revision -1 is not in its history"},
		"no history":                 {err: "its current revision 1 is not in its history"},
	} {
		t.Run(name, func(t *testing.T) {
			current := &types.Release{Revision: 1, CreatedAt: releaseCreated}
			if len(tc.history) > 0 {
				current = tc.history[0]
			}
			got, why, err := pickRollbackTarget(releaseRevisions(current, tc.history), current.Revision, tc.to)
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

// Servers up to dev.149 kept the creation time only on revision 1.
func TestReleaseRevisions_WithoutCreationTimes(t *testing.T) {
	const ok, failed = types.ReleaseStatusDeployed, types.ReleaseStatusFailed
	at := releaseCreated
	// life returns one lifetime of a release, oldest first.
	life := func(statuses ...types.ReleaseStatus) []*types.Release {
		var recs []*types.Release
		created := at
		for i, final := range statuses {
			for _, s := range []types.ReleaseStatus{types.ReleaseStatusPending, final} {
				recs = append(recs, &types.Release{Revision: i + 1, Status: s, CreatedAt: created, UpdatedAt: at})
				at = at.Add(time.Minute)
			}
			created = time.Time{}
		}
		return recs
	}
	// listed is how History returns records: by revision, newest first.
	listed := func(recs []*types.Release) []*types.Release {
		out := slices.Clone(recs)
		slices.Reverse(out)
		slices.SortStableFunc(out, func(a, b *types.Release) int { return b.Revision - a.Revision })
		return out
	}

	for name, purged := range map[string][]*types.Release{
		"never purged": nil,
		"purged at 1":  life(ok),
		"purged at 2":  life(ok, ok),
		"purged at 4":  life(ok, ok, ok, ok),
		"purged twice": append(life(ok, ok, ok), life(ok, ok)...),
	} {
		t.Run(name, func(t *testing.T) {
			now := life(ok, failed, ok)
			revs := releaseRevisions(now[len(now)-1], listed(append(slices.Clone(purged), now...)))
			require.Len(t, revs, 3)
			for i, want := range []struct {
				number   int
				deployed bool
			}{{3, true}, {2, false}, {1, true}} {
				require.Equal(t, want.number, revs[i].number)
				require.Equal(t, want.deployed, revs[i].deployed, "revision %d", want.number)
				require.Same(t, now[2*want.number-1], revs[i].final)
				require.Same(t, now[2*want.number-2], revs[i].intent)
			}
		})
	}
}

// Servers up to dev.149 had no lock: a slow detached cast that failed after a
// newer one had deployed put the release back at its own, lower revision.
func TestReleaseRevisions_AfterOverlappingCasts(t *testing.T) {
	const pending, ok, failed = types.ReleaseStatusPending, types.ReleaseStatusDeployed, types.ReleaseStatusFailed
	var recs []*types.Release // oldest first
	add := func(revision int, status types.ReleaseStatus, contents string) *types.Release {
		rec := &types.Release{Revision: revision, Status: status, RenderedDigest: contents,
			UpdatedAt: releaseCreated.Add(time.Duration(len(recs)) * time.Minute)}
		if revision == 1 {
			rec.CreatedAt = releaseCreated
		}
		recs = append(recs, rec)
		return rec
	}
	pick := func(current *types.Release, to int) releaseRevision {
		t.Helper()
		listed := slices.Clone(recs)
		slices.Reverse(listed)
		slices.SortStableFunc(listed, func(a, b *types.Release) int { return b.Revision - a.Revision })
		got, _, err := pickRollbackTarget(releaseRevisions(current, listed), current.Revision, to)
		require.NoError(t, err)
		return got
	}

	add(1, pending, "A")
	add(1, ok, "A")
	add(2, pending, "B")
	add(2, ok, "B")
	add(3, pending, "slow")
	add(4, pending, "fix")
	add(4, ok, "fix")
	current := add(3, failed, "slow")
	require.Equal(t, 2, pick(current, 0).number)
	require.Equal(t, "fix", pick(current, 4).final.RenderedDigest)

	// The next cast reuses revision 4.
	intent := add(4, pending, "next")
	current = add(4, failed, "next")
	require.Equal(t, 2, pick(current, 0).number)
	reused := pick(current, 4)
	require.Same(t, current, reused.final)
	require.Same(t, intent, reused.intent)
	require.False(t, reused.deployed, "only the older cast deployed")

	// The slow cast can also deploy late, over the newer one.
	recs = recs[:7]
	current = add(3, ok, "slow")
	require.Equal(t, 2, pick(current, 0).number)
}

func TestSecretNotes(t *testing.T) {
	secrets := map[string]*types.Secret{}
	for name, value := range map[string]string{
		"plain":  "x",
		"inside": "{{ secret:plain/v }}",
		"url":    "{{ secret:base/pw }}@{{ secret:base/pw }}@{{ secret:host.infra.rune/v }}",
		"deep":   "{{ secret:url/v }}",
	} {
		secrets[name] = &types.Secret{Name: name, Namespace: "default", Data: map[string]string{"v": value}}
	}
	notes, err := secretNotes(secrets, 3)
	require.NoError(t, err)
	require.Equal(t, []string{
		"These secrets go back to their contents at revision 3: default/inside, default/plain",
		"These secrets are built from others outside the release, and use their current values: " +
			"default/deep (from default/base, infra/host), default/url (from default/base, infra/host)",
	}, notes)

	notes, err = secretNotes(nil, 3)
	require.NoError(t, err)
	require.Empty(t, notes)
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

func TestUnchangedRelease(t *testing.T) {
	then := &types.Release{Revision: 3, Status: types.ReleaseStatusDeployed, CreatedAt: releaseCreated}
	same := *then
	require.True(t, unchangedRelease(then, &same))
	require.False(t, unchangedRelease(then, nil), "purged")
	for name, change := range map[string]func(*types.Release){
		"cast":                  func(r *types.Release) { r.Revision++ },
		"uninstalled":           func(r *types.Release) { r.Status = types.ReleaseStatusUninstalled },
		"purged and cast again": func(r *types.Release) { r.CreatedAt = releaseCreated.Add(time.Hour) },
	} {
		now := *then
		change(&now)
		require.False(t, unchangedRelease(then, &now), name)
	}
}

func TestApproveRollback(t *testing.T) {
	prune := &client.Plan{Applyable: true, Changes: []client.PlannedChange{
		{Action: "update", ResourceType: "service", Name: "web"},
		{Action: "prune", ResourceType: "volume", Name: "data"},
	}}
	var out bytes.Buffer

	// go test gives no terminal, as in CI.
	err := approveRollback(&out, "app", "default", prune, []string{"a note"}, &castOptions{}, false)
	require.ErrorContains(t, err, "--yes")
	require.Contains(t, out.String(), "volume/data")
	require.Contains(t, out.String(), "a note")
	require.NoError(t, approveRollback(&out, "app", "default", prune, nil, &castOptions{yes: true}, false))

	update := &client.Plan{Applyable: true, Changes: prune.Changes[:1]}
	require.NoError(t, approveRollback(&out, "app", "default", update, nil, &castOptions{}, false))

	require.ErrorContains(t, approveRollback(&out, "app", "default", &client.Plan{}, nil, &castOptions{yes: true}, false), "--adopt")
}

func TestApproveRollback_DryRunShowsThePlanAndDoesNotAsk(t *testing.T) {
	var out bytes.Buffer
	plan := &client.Plan{Applyable: true, Changes: []client.PlannedChange{{Action: "prune", ResourceType: "volume", Name: "data"}}}
	require.NoError(t, approveRollback(&out, "app", "default", plan, []string{"a note"}, &castOptions{}, true))
	require.Contains(t, out.String(), "volume/data")
	require.Contains(t, out.String(), "a note")

	plan.Applyable = false
	require.ErrorContains(t, approveRollback(&out, "app", "default", plan, nil, &castOptions{}, true), "with --adopt",
		"a dry run fails where the rollback would")
}

func TestSecretUnreadable(t *testing.T) {
	require.ErrorContains(t, secretUnreadable(fmt.Errorf("secret %w: a/b", client.ErrNotFound)), "Create it")
	require.ErrorContains(t, secretUnreadable(fmt.Errorf("%w: no", client.ErrPermissionDenied)), "secrets:reveal")
	other := errors.New("service unavailable")
	require.Equal(t, other, secretUnreadable(other))
}

func TestValuesUnreadable(t *testing.T) {
	denied := valuesUnreadable(fmt.Errorf("%w: no", client.ErrPermissionDenied))
	require.ErrorContains(t, denied, "releases:reveal")
	require.ErrorContains(t, denied, "cast the old version again")

	other := valuesUnreadable(errors.New("service unavailable"))
	require.ErrorContains(t, other, "service unavailable")
	require.NotContains(t, other.Error(), "releases:reveal")
}

func TestRenderRevision_LeavesOutTheRenderedText(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(root+"/casts", 0o755))
	require.NoError(t, os.WriteFile(root+"/runeset.yaml", []byte("name: app\nversion: 0.1.0\n"), 0o600))
	require.NoError(t, os.WriteFile(root+"/casts/web.yaml", []byte("service:\n  name: web\n  image: i\n  scale: rndrd\n"), 0o600))
	archive := t.TempDir() + "/app.runeset.tgz"
	require.NoError(t, tarGzDir(root, archive))

	opts := &castOptions{releaseName: "app"}
	opts.namespace = "default"
	rc, err := resolvePackageArchive(archive, opts)
	require.NoError(t, err)
	defer rc.cleanup()
	_, err = renderRunesetValues(rc, opts, map[string]interface{}{})
	require.ErrorContains(t, err, "rndrd", "otherwise this checks nothing")

	rec := &types.Release{RenderedDigest: "d", Source: types.ReleaseSource{Type: types.RunesetSourceTypePackageArchive, Location: archive}}
	_, cleanup, err := renderRevision(nil, releaseRevision{number: 1, final: rec, intent: rec}, opts)
	defer cleanup()
	require.ErrorContains(t, err, "no longer renders")
	require.NotContains(t, err.Error(), "rndrd")
}

func TestReleaseCommands_LookWhereCastPutsTheRelease(t *testing.T) {
	const key = "contexts.default.defaultNamespace"
	old := viper.Get(key)
	defer viper.Set(key, old)

	for _, cmd := range newReleaseCmd().Commands() {
		for _, tc := range []struct{ context, flag, want string }{
			{"", "", "default"}, {"prod", "", "prod"}, {"prod", "dev", "dev"}, {"", "dev", "dev"},
		} {
			viper.Set(key, tc.context)
			require.NoError(t, cmd.Flags().Set("namespace", tc.flag))
			require.NotNil(t, cmd.PreRun, cmd.Name())
			cmd.PreRun(cmd, nil)
			require.Equal(t, tc.want, cmd.Flag("namespace").Value.String(), cmd.Name())
			require.Equal(t, tc.want, releaseNamespace(tc.flag))
		}
	}
}

func TestApproveRollback_Moves(t *testing.T) {
	plan := func(action string) *client.Plan {
		return &client.Plan{Applyable: true, Namespace: "default", Changes: []client.PlannedChange{
			{Action: action, ResourceType: "volume", Name: "data", Namespace: "default"},
			{Action: "prune", ResourceType: "volume", Name: "data", Namespace: "prod"},
		}}
	}
	err := approveRollback(io.Discard, "app", "default", plan("create"), nil, &castOptions{yes: true}, false)
	require.ErrorContains(t, err, "volume data: prod → default")
	require.ErrorContains(t, err, "--move")
	require.NoError(t, approveRollback(io.Discard, "app", "default", plan("create"), nil, &castOptions{yes: true, move: true}, false))
	require.NoError(t, approveRollback(io.Discard, "app", "default", plan("update"), nil, &castOptions{yes: true}, false),
		"the release has it in both now, so only one goes")
}

// It was accepted once, and Docker does start a container with such a name.
func TestRenderRevision_KeepsAnUnusableEnvName(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(root+"/casts", 0o755))
	require.NoError(t, os.WriteFile(root+"/runeset.yaml", []byte("name: app\nversion: 0.1.0\n"), 0o600))
	require.NoError(t, os.WriteFile(root+"/casts/web.yaml", []byte("service:\n  name: web\n  image: i\n  scale: 1\n  env:\n    \"A=B\": x\n"), 0o600))
	archive := t.TempDir() + "/app.runeset.tgz"
	require.NoError(t, tarGzDir(root, archive))

	opts := &castOptions{releaseName: "app"}
	opts.namespace = "default"
	rc, err := resolvePackageArchive(archive, opts)
	require.NoError(t, err)
	defer rc.cleanup()
	_, err = renderRunesetRelease(rc, opts)
	require.ErrorContains(t, err, `contains "="`, "a cast refuses it")

	rendered, err := renderRunesetValues(rc, opts, map[string]interface{}{})
	require.NoError(t, err)
	require.NoError(t, rendered.lint())
}

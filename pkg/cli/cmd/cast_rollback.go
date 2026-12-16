package cmd

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

// runReleaseRollback casts an earlier revision of a release again, as a new
// revision. The server keeps a revision's source, values and a digest of what
// it rendered, but not the rendered resources, so this renders them again and
// refuses unless the result matches what the revision deployed.
func runReleaseRollback(namespace, name string, toRevision int, opts *castOptions) error {
	api, err := newAPIClient("", "")
	if err != nil {
		return err
	}
	defer api.Close()
	rcl := client.NewReleaseClient(api)

	current, err := rcl.GetRelease(namespace, name)
	if err != nil {
		return err
	}
	history, err := rcl.History(namespace, name)
	if err != nil {
		return err
	}
	target, why, err := pickRollbackTarget(releaseRevisions(current, history), toRevision)
	if err != nil {
		return fmt.Errorf("cannot roll back %s/%s: %w", namespace, name, err)
	}
	fmt.Fprintf(os.Stderr, "Rolling back %s/%s to revision %d (%s)\n", namespace, name, target.number, why)

	rollbackOpts := *opts
	rollbackOpts.releaseName = name
	rollbackOpts.namespace = namespace
	rendered, cleanup, err := renderRevision(rcl, target, &rollbackOpts)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return fmt.Errorf("cannot roll back %s/%s to revision %d, nothing was changed: %w", namespace, name, target.number, err)
	}
	if err := rendered.lint(); err != nil {
		return err
	}
	if err := rendered.resolveSecretTemplates(api); err != nil {
		return err
	}

	spec := rendered.toReleaseSpec(name, target.final.Source, &rollbackOpts)
	plan, err := rcl.PlanSpec(spec)
	if err != nil {
		return err
	}
	if err := approveRollback(os.Stdout, name, namespace, plan, &rollbackOpts); err != nil {
		return err
	}

	timeout, err := time.ParseDuration(opts.timeoutStr)
	if err != nil {
		return fmt.Errorf("invalid timeout value: %w", err)
	}
	var rel *types.Release
	err = runWithSpinner("Applying…", func() error {
		var castErr error
		rel, plan, castErr = rcl.Cast(spec, client.CastPayloads{
			Services:   rendered.payloads.services,
			Secrets:    rendered.payloads.secrets,
			Configmaps: rendered.payloads.configmaps,
			Volumes:    rendered.payloads.volumes,
		}, timeout)
		return castErr
	})
	if err != nil {
		return err
	}
	fmt.Printf("%s Release %s/%s rolled back to the contents of revision %d (now revision %d)\n",
		format.Success("✓"), namespace, name, target.number, rel.Revision)
	printPlanNotes(os.Stdout, plan)
	return nil
}

// approveRollback shows the plan and returns an error unless it may be applied.
func approveRollback(w io.Writer, name, namespace string, plan *client.Plan, opts *castOptions) error {
	renderPlanBlock(w, name, namespace, 0, plan)
	fmt.Fprintln(w)
	if !plan.Applyable {
		return fmt.Errorf("plan has unresolved ownership conflicts; cast the old version again with --adopt to take ownership")
	}
	ok, err := confirmApply(plan, opts)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("rollback aborted by user")
	}
	return nil
}

// releaseRevision is one revision of a release, out of the several records its
// history keeps for it.
type releaseRevision struct {
	number   int
	deployed bool
	// final is the revision's newest record.
	final *types.Release
	// intent is its oldest, written before anything was applied. A failed
	// atomic cast replaces the owned set on later records.
	intent *types.Release
}

// releaseRevisions groups history, newest first, by revision. A purged release
// leaves its history behind and starts again at revision 1, so records from
// before current was created are left out.
func releaseRevisions(current *types.Release, history []*types.Release) []releaseRevision {
	var revs []releaseRevision
	for _, rec := range history {
		if rec.Revision > current.Revision || !rec.CreatedAt.Equal(current.CreatedAt) {
			continue
		}
		if len(revs) == 0 || revs[len(revs)-1].number != rec.Revision {
			revs = append(revs, releaseRevision{number: rec.Revision, final: rec})
		}
		rev := &revs[len(revs)-1]
		rev.intent = rec
		rev.deployed = rev.deployed || rec.Status == types.ReleaseStatusDeployed
	}
	return revs
}

// pickRollbackTarget returns the revision to roll back to and why. With to 0 it
// is the last one deployed before the current revision. If the current revision
// deployed the same contents as an earlier one, as a rollback does, it counts
// back from that one: otherwise a second rollback would return to the version
// the first one left.
func pickRollbackTarget(revs []releaseRevision, to int) (releaseRevision, string, error) {
	if len(revs) == 0 {
		return releaseRevision{}, "", fmt.Errorf("it has no revision history")
	}
	if to != 0 {
		for _, rev := range revs {
			if rev.number != to {
				continue
			}
			if !rev.deployed {
				return rev, "chosen with --to; it never finished deploying", nil
			}
			return rev, "chosen with --to", nil
		}
		return releaseRevision{}, "", fmt.Errorf("revision %d is not in its history", to)
	}

	switch current := revs[0]; current.final.Status {
	case types.ReleaseStatusUninstalled, types.ReleaseStatusUninstalling:
		return releaseRevision{}, "", fmt.Errorf("it is %s; pass --to with the revision to install again", current.final.Status)
	}
	from := 0
	for i := 1; i < len(revs); i++ {
		digest := revs[from].final.RenderedDigest
		if digest != "" && revs[i].deployed && revs[i].final.RenderedDigest == digest {
			from = i
		}
	}
	basis := fmt.Sprintf("revision %d", revs[0].number)
	if from > 0 {
		basis = fmt.Sprintf("revision %d, whose contents revision %d repeats", revs[from].number, revs[0].number)
	}
	for _, rev := range revs[from+1:] {
		if rev.deployed {
			return rev, "the last one deployed before " + basis, nil
		}
	}
	return releaseRevision{}, "", fmt.Errorf("nothing was deployed before %s", basis)
}

// renderRevision renders rev again from its source and stored values, and
// returns an error unless the result is what rev deployed.
func renderRevision(rcl *client.ReleaseClient, rev releaseRevision, opts *castOptions) (*renderedRelease, func(), error) {
	if rev.final.RenderedDigest == "" {
		return nil, nil, recastInstead("the revision doesn't record what it deployed, so there is no way to check that this would be the same")
	}
	rc, err := reproducibleSource(rev.final.Source, opts)
	if err != nil {
		return nil, nil, recastInstead(err.Error())
	}
	// Never nil, which would merge today's defaults and environment instead.
	values := map[string]interface{}{}
	// The history leaves values out because they can hold secrets, so fetch
	// them, and only when there are some.
	if rev.final.HasValues {
		recorded, err := rcl.RevealValues(opts.namespace, opts.releaseName, rev.number)
		if err != nil {
			return nil, rc.cleanup, fmt.Errorf("reading its recorded values requires the releases:reveal "+
				"permission (they may contain secrets): %w", err)
		}
		if recorded != nil {
			values = recorded
		}
	}
	rendered, err := renderRunesetValues(rc, opts, values)
	if err != nil {
		return nil, rc.cleanup, recastInstead(fmt.Sprintf("%s no longer renders: %v", rev.final.Source.Location, err))
	}
	if !rendered.matches(rev.intent) {
		return nil, rc.cleanup, recastInstead(fmt.Sprintf("%s no longer gives what the revision deployed. "+
			"It has probably changed since, or a different version of rune rendered it", rev.final.Source.Location))
	}
	return rendered, rc.cleanup, nil
}

// matches reports whether r is what rel set out to deploy. The digest covers
// the rendered text; comparing the resources too catches a version of rune
// that reads the same text differently.
func (r *renderedRelease) matches(rel *types.Release) bool {
	if r.digest != rel.RenderedDigest {
		return false
	}
	want := map[string]bool{}
	for _, ref := range append(append([]types.OwnerRef{}, rel.Owns...), rel.References...) {
		want[ref.Key()] = true
	}
	got := map[string]bool{}
	for _, res := range r.resources {
		if !want[res.Ref.Key()] {
			return false
		}
		got[res.Ref.Key()] = true
	}
	return len(got) == len(want)
}

// recastInstead explains why a revision can't be rolled back to, and the way
// to get it back that always works.
func recastInstead(why string) error {
	return fmt.Errorf("%s.\nTo go back, cast the old version again with the same --release, --namespace, --set "+
		"and values files. Check the plan with --dry-run first", why)
}

// reproducibleSource fetches a revision's runeset again. Local directories and
// loose cast files are refused: there is no package to go back to.
func reproducibleSource(src types.ReleaseSource, opts *castOptions) (*resolvedCast, error) {
	switch src.Type {
	case types.RunesetSourceTypeRemoteArchive:
		return resolveRemoteArchive(src.Location, opts)
	case types.RunesetSourceTypePackageArchive:
		if !utils.FileExists(src.Location) {
			return nil, fmt.Errorf("package %q is no longer there", src.Location)
		}
		return resolvePackageArchive(src.Location, opts)
	case types.RunesetSourceTypeGitHub:
		loc := src.Location
		if src.Ref != "" && !strings.Contains(loc, "@") {
			loc = loc + "@" + src.Ref
		}
		return resolveGitHub(loc, opts)
	case types.RunesetSourceTypeDirectory:
		return nil, fmt.Errorf("the revision was cast from local files (%s), not a package, so they may have changed", src.Location)
	default:
		return nil, fmt.Errorf("unknown source type %q", src.Type)
	}
}

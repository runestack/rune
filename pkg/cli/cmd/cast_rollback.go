package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

// runReleaseRollback casts an earlier revision of a release again, as a new
// revision. The server keeps a revision's source, values and a digest of what
// it rendered, but not the rendered resources, so this renders them again and
// refuses unless the result matches what the revision deployed.
func runReleaseRollback(namespace, name string, toRevision int, opts *castOptions) error {
	timeout, err := time.ParseDuration(opts.timeoutStr)
	if err != nil {
		return fmt.Errorf("invalid timeout value: %w", err)
	}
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
	target, why, err := pickRollbackTarget(releaseRevisions(current, history), current.Revision, toRevision)
	if err != nil {
		return fmt.Errorf("cannot roll back %s/%s, nothing was changed: %w", namespace, name, err)
	}
	fmt.Fprintf(os.Stderr, "Rolling back %s/%s to revision %d (%s)\n", namespace, name, target.number, why)
	refused := func(why error) error {
		return fmt.Errorf("cannot roll back %s/%s to revision %d, nothing was changed: %w", namespace, name, target.number, why)
	}

	rollbackOpts := *opts
	rollbackOpts.releaseName = name
	rollbackOpts.namespace = namespace
	// A package can use the mode, so a dry run must render as the real one would.
	rollbackOpts.dryRun = false
	// The release stays where it is, whatever runeset.yaml says.
	rollbackOpts.namespaceGiven = true
	rendered, cleanup, err := renderRevision(rcl, target, &rollbackOpts)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return refused(err)
	}
	spec, shown, err := planRollback(api, current, target, rendered, &rollbackOpts, opts.dryRun)
	if err != nil {
		return refused(err)
	}
	if opts.dryRun {
		fmt.Println(format.Dim("dry-run: nothing was rolled back. Run it again without --dry-run to do it."))
		return nil
	}

	var rel *types.Release
	var plan *client.Plan
	err = runShowing("Applying…", func(show func(func(io.Writer))) error {
		return watchCrashes(api, shown, rendered.payloads.services, show, func() error {
			var castErr error
			rel, plan, castErr = rcl.Cast(spec, client.CastPayloads{
				Services:   rendered.payloads.services,
				Secrets:    rendered.payloads.secrets,
				Configmaps: rendered.payloads.configmaps,
				Volumes:    rendered.payloads.volumes,
			}, timeout)
			return castErr
		})
	})
	if errors.Is(err, client.ErrPlanChanged) {
		showNewPlan(os.Stdout, rcl, spec)
		return refused(overtaken(err, target.number))
	}
	if err != nil {
		return err
	}
	fmt.Printf("%s Release %s/%s rolled back to the contents of revision %d (now revision %d)\n",
		format.Success("✓"), namespace, name, target.number, rel.Revision)
	printPlanNotes(os.Stdout, withoutNotes(plan, shown))
	return nil
}

// planRollback shows what casting rendered would do, and returns the spec to
// cast and the plan it showed, or an error if it may not be cast.
func planRollback(api *client.Client, current *types.Release, target releaseRevision, rendered *renderedRelease,
	opts *castOptions, dryRun bool) (release.ReleaseSpec, *client.Plan, error) {
	none := release.ReleaseSpec{}
	if err := rendered.lint(); err != nil {
		return none, nil, err
	}
	notes, err := secretNotes(rendered.payloads.secrets, target.number)
	if err != nil {
		return none, nil, err
	}
	if err := rendered.resolveSecretTemplates(api); err != nil {
		return none, nil, secretUnreadable(err)
	}

	rcl := client.NewReleaseClient(api)
	spec := rendered.toReleaseSpec(opts.releaseName, target.final.Source, opts)
	spec.RollbackOf = target.number
	plan, err := rcl.PlanSpec(spec)
	if err != nil {
		return none, nil, err
	}
	// Which revision to go back to was decided from the current one, and fetching
	// its package can take a while. From here on, the server checks the plan.
	now, err := rcl.GetRelease(opts.namespace, opts.releaseName)
	if err != nil && !errors.Is(err, client.ErrNotFound) {
		return none, nil, err
	}
	if !unchangedRelease(current, now) {
		return none, nil, overtaken(errors.New("the release has changed since this started"), target.number)
	}
	spec.Expected = plan.Expected()
	return spec, plan, approveRollback(os.Stdout, opts.releaseName, opts.namespace, plan, notes, opts, dryRun)
}

// unchangedRelease reports whether now, nil if it is gone, is still the release
// that then was. Uninstalling it keeps the revision, and a purged one starts again at 1.
func unchangedRelease(then, now *types.Release) bool {
	return now != nil && now.Revision == then.Revision && now.Status == then.Status && now.CreatedAt.Equal(then.CreatedAt)
}

// overtaken names the revision, since the default may be another one now.
func overtaken(why error, revision int) error {
	return fmt.Errorf("%w. Check 'rune release history' and run it again, with --to %d if you still want that revision", why, revision)
}

// secretUnreadable adds what to do about a secret from outside the release.
func secretUnreadable(err error) error {
	switch {
	case errors.Is(err, client.ErrNotFound):
		return fmt.Errorf("%w. Create it, then roll back again", err)
	case errors.Is(err, client.ErrPermissionDenied):
		return fmt.Errorf("%w. You need the secrets:reveal permission for it", err)
	}
	return err
}

// secretNotes says what a rollback to revision does to the release's secrets.
// The plan can't: it shows only that they are updated. Those built from secrets
// outside the release get today's values, which the digest doesn't cover.
func secretNotes(secrets map[string]*types.Secret, revision int) ([]string, error) {
	byKey := map[secretKey]*types.Secret{}
	for _, s := range secrets {
		byKey[secretKey{Namespace: s.Namespace, Name: s.Name}] = s
	}
	var restored, current []string
	for key, s := range byKey {
		outside, err := outsideRefs(byKey, s, map[secretKey]bool{key: true})
		if err != nil {
			return nil, err
		}
		if len(outside) == 0 {
			restored = append(restored, key.String())
			continue
		}
		slices.Sort(outside)
		current = append(current, fmt.Sprintf("%s (from %s)", key, strings.Join(slices.Compact(outside), ", ")))
	}
	slices.Sort(restored)
	slices.Sort(current)

	var notes []string
	if len(restored) > 0 {
		notes = append(notes, fmt.Sprintf("These secrets go back to their contents at revision %d: %s",
			revision, strings.Join(restored, ", ")))
	}
	if len(current) > 0 {
		notes = append(notes, "These secrets are built from others outside the release, and use their current values: "+
			strings.Join(current, ", "))
	}
	return notes, nil
}

// outsideRefs lists the secrets outside the release that s is built from,
// directly or through others in it.
func outsideRefs(release map[secretKey]*types.Secret, s *types.Secret, seen map[secretKey]bool) ([]string, error) {
	refs, err := secretRefsForSecret(s)
	if err != nil {
		return nil, err
	}
	var outside []string
	for _, ref := range refs {
		key := secretKey{Namespace: ref.Namespace, Name: ref.Name}
		inside, ok := release[key]
		if !ok {
			outside = append(outside, key.String())
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		more, err := outsideRefs(release, inside, seen)
		if err != nil {
			return nil, err
		}
		outside = append(outside, more...)
	}
	return outside, nil
}

// approveRollback shows the plan and returns an error unless it may be applied.
// A dry run doesn't ask.
func approveRollback(w io.Writer, name, namespace string, plan *client.Plan, notes []string, opts *castOptions, dryRun bool) error {
	renderPlanBlock(w, name, namespace, 0, plan)
	for _, note := range notes {
		fmt.Fprintf(w, "\n%s\n", note)
	}
	fmt.Fprintln(w)
	if err := usedVolumeError(plan, true); err != nil {
		return err
	}
	if !plan.Applyable {
		return fmt.Errorf("plan has unresolved ownership conflicts; cast the old version again with --adopt to take ownership")
	}
	if moves := plan.Expected().Moves(true); len(moves) > 0 && !opts.move {
		return fmt.Errorf("it would move resources to another namespace, which deletes the old ones and doesn't move their data:\n  - %s\n"+
			"If you want that, roll back with --move", strings.Join(moves, "\n  - "))
	}
	if err := refuseKeyBlockedSecretPrune(plan); err != nil {
		return err
	}
	if dryRun {
		return nil
	}
	ok, err := confirmApply(plan, opts)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("aborted by user")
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

// releaseRevisions groups history, newest first, by revision.
//
// Servers up to dev.149 could give two casts the same revision when they
// overlapped. Each cast starts with a pending record, so for such a revision
// this keeps the newest cast's records and leaves the older one's out.
func releaseRevisions(current *types.Release, history []*types.Release) []releaseRevision {
	var revs []releaseRevision
	for _, rec := range sincePurge(current, history) {
		if len(revs) == 0 || revs[len(revs)-1].number != rec.Revision {
			revs = append(revs, releaseRevision{number: rec.Revision, final: rec})
		}
		rev := &revs[len(revs)-1]
		if rev.intent != nil && rev.intent.Status == types.ReleaseStatusPending {
			continue
		}
		rev.intent = rec
		rev.deployed = rev.deployed || rec.Status == types.ReleaseStatusDeployed
	}
	return revs
}

// sincePurge returns the part of history that belongs to current. A purged
// release leaves its history behind and starts again at revision 1.
//
// All of a release's records carry its creation time, except on servers up to
// dev.149, which kept it only on revision 1; later servers carry that gap
// forward. So without one, this takes it from the newest record that has it,
// which is revision 1 of the current release, and keeps what was written since.
func sincePurge(current *types.Release, history []*types.Release) []*types.Release {
	mine := func(rec *types.Release) bool { return rec.CreatedAt.Equal(current.CreatedAt) }
	if current.CreatedAt.IsZero() {
		var first types.Release
		for _, rec := range history {
			if !rec.CreatedAt.IsZero() && rec.UpdatedAt.After(first.UpdatedAt) {
				first = *rec
			}
		}
		mine = func(rec *types.Release) bool { return !rec.UpdatedAt.Before(first.CreatedAt) }
	}
	var out []*types.Release
	for _, rec := range history {
		if mine(rec) {
			out = append(out, rec)
		}
	}
	return out
}

// pickRollbackTarget returns the revision to roll back to and why. With to 0 it
// is the last one deployed before the current revision, or, if that is itself a
// rollback, before the revision it restored: otherwise a second rollback would
// return to the version the first one left.
func pickRollbackTarget(revs []releaseRevision, current, to int) (releaseRevision, string, error) {
	find := func(number int) int {
		return slices.IndexFunc(revs, func(rev releaseRevision) bool { return rev.number == number })
	}
	if to != 0 {
		i := find(to)
		if i < 0 {
			return releaseRevision{}, "", fmt.Errorf("revision %d is not in its history", to)
		}
		if !revs[i].deployed {
			return revs[i], "chosen with --to; it never finished deploying", nil
		}
		return revs[i], "chosen with --to", nil
	}

	i := find(current)
	if i < 0 {
		return releaseRevision{}, "", fmt.Errorf("its current revision %d is not in its history", current)
	}
	revs = revs[i:]
	switch status := revs[0].final.Status; status {
	case types.ReleaseStatusUninstalled, types.ReleaseStatusUninstalling:
		return releaseRevision{}, "", fmt.Errorf("it is %s; pass --to with the revision to install again", status)
	}
	from := restoredFrom(revs)
	unclear := checkNotARepeat(revs, from)
	basis := fmt.Sprintf("revision %d", revs[from].number)
	if from > 0 {
		basis += fmt.Sprintf(", which revision %d restored", current)
	}
	target, ok := lastDifferent(revs, from)
	if restored := revs[0].final.RollbackOf; restored != 0 && !revs[0].deployed {
		further := "There is nothing further back"
		if unclear != nil {
			further = "Otherwise: " + unclear.Error()
		} else if ok {
			further = fmt.Sprintf("To go further back, pass --to %d", target.number)
		}
		return releaseRevision{}, "", fmt.Errorf("revision %d was a rollback to revision %d that hasn't finished.\n"+
			"To try it again, pass --to %d. %s", current, restored, restored, further)
	}
	if unclear != nil {
		return releaseRevision{}, "", unclear
	}
	if !ok {
		return releaseRevision{}, "", fmt.Errorf("nothing different was deployed before %s", basis)
	}
	return target, "the last different one deployed before " + basis, nil
}

// restoredFrom follows rollbacks back from the current revision to the one
// whose contents it has, and returns its index.
func restoredFrom(revs []releaseRevision) int {
	from := 0
	for i := 1; i < len(revs); i++ {
		if revs[i].number == revs[from].final.RollbackOf {
			from = i
		}
	}
	return from
}

// lastDifferent returns the last revision deployed before revs[from] that
// doesn't have the current contents, which would change nothing.
func lastDifferent(revs []releaseRevision, from int) (releaseRevision, bool) {
	for _, rev := range revs[from+1:] {
		if rev.deployed && !sameContents(rev, revs[0]) {
			return rev, true
		}
	}
	return releaseRevision{}, false
}

// checkNotARepeat returns an error if revs[from] may be a rollback that wasn't
// recorded as one, because an older server or CLI made it, and that would
// change where to go back to.
func checkNotARepeat(revs []releaseRevision, from int) error {
	oldest := from
	for i := from; i < len(revs); i++ {
		if revs[i].deployed && sameContents(revs[i], revs[0]) {
			oldest = i
		}
	}
	before, ok := lastDifferent(revs, from)
	if oldest == from || !ok {
		return nil
	}
	ifRollback := "there is nothing to go back to"
	if earlier, ok := lastDifferent(revs, oldest); ok {
		if earlier.number == before.number {
			return nil
		}
		ifRollback = fmt.Sprintf("pass --to %d", earlier.number)
	}
	return fmt.Errorf("revision %d has the same contents as revision %d, and isn't recorded as a rollback.\n"+
		"If it was one, %s. If not, pass --to %d", revs[from].number, revs[oldest].number, ifRollback, before.number)
}

// sameContents compares the resources too, as the same text can be deployed to
// other namespaces.
func sameContents(a, b releaseRevision) bool {
	if a.final.RenderedDigest == "" || a.final.RenderedDigest != b.final.RenderedDigest || len(a.intent.Owns) != len(b.intent.Owns) {
		return false
	}
	for _, ref := range a.intent.Owns {
		if !slices.Contains(b.intent.Owns, ref) {
			return false
		}
	}
	return true
}

// renderRevision renders rev again from its source and stored values, and
// returns an error unless the result is what rev deployed.
func renderRevision(rcl *client.ReleaseClient, rev releaseRevision, opts *castOptions) (*renderedRelease, func(), error) {
	if err := checkReproducible(rev); err != nil {
		return nil, nil, recastInstead(err.Error())
	}
	rc, err := fetchSource(rev.final.Source, opts)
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
			return nil, rc.cleanup, valuesUnreadable(err)
		}
		if recorded != nil {
			values = recorded
		}
	}
	rendered, err := renderRunesetValues(rc, opts, values)
	if err != nil {
		// The error is left out because it can quote the rendered text.
		return nil, rc.cleanup, recastInstead(fmt.Sprintf("%s no longer renders with the revision's stored values. "+
			"It has probably changed since. Otherwise this version of rune reads it differently", rev.final.Source.Location))
	}
	if !rendered.matches(rev.intent) {
		// The revision may have put everything in the release's namespace.
		// Earlier versions of rune always did.
		override := *opts
		override.overrideNamespace = true
		if again, err := renderRunesetValues(rc, &override, values); err == nil && again.matches(rev.intent) {
			return again, rc.cleanup, nil
		}
		return nil, rc.cleanup, recastInstead(fmt.Sprintf("%s no longer gives what the revision deployed. "+
			"It has probably changed since. Otherwise another version of rune rendered it, or it uses a value that isn't "+
			"stored exactly, such as a date", rev.final.Source.Location))
	}
	return rendered, rc.cleanup, nil
}

func valuesUnreadable(err error) error {
	if errors.Is(err, client.ErrPermissionDenied) {
		return recastInstead("you need the releases:reveal permission to read the revision's stored values, as they can hold secrets")
	}
	return fmt.Errorf("reading the revision's stored values: %w", err)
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

// checkReproducible returns why a revision can't be rolled back to, as far as
// that shows without fetching anything. Local directories and loose cast files
// are refused: there is no package to go back to.
func checkReproducible(rev releaseRevision) error {
	if rev.final.RenderedDigest == "" {
		return errors.New("the revision doesn't record what it deployed, so there is no way to check that this would be the same")
	}
	switch src := rev.final.Source; src.Type {
	case types.RunesetSourceTypeRemoteArchive, types.RunesetSourceTypeGitHub:
		return nil
	case types.RunesetSourceTypePackageArchive:
		if utils.FileExists(src.Location) {
			return nil
		}
		why := fmt.Sprintf("package %q is no longer there", src.Location)
		if !filepath.IsAbs(src.Location) {
			why += ". The path is relative to the directory it was cast from"
		}
		return errors.New(why)
	case types.RunesetSourceTypeDirectory:
		return fmt.Errorf("the revision was cast from local files (%s), not a package, so they may have changed", src.Location)
	default:
		return fmt.Errorf("unknown source type %q", src.Type)
	}
}

// fetchSource fetches the runeset of a revision that passed checkReproducible.
func fetchSource(src types.ReleaseSource, opts *castOptions) (*resolvedCast, error) {
	switch src.Type {
	case types.RunesetSourceTypeRemoteArchive:
		rc, err := resolveRemoteArchive(src.Location, opts)
		if err != nil {
			return nil, fmt.Errorf("%w. If its URL had a username, password or query, they aren't stored with the release", err)
		}
		return rc, nil
	case types.RunesetSourceTypePackageArchive:
		return resolvePackageArchive(src.Location, opts)
	case types.RunesetSourceTypeGitHub:
		loc := src.Location
		if src.Ref != "" && !strings.Contains(loc, "@") {
			loc = loc + "@" + src.Ref
		}
		return resolveGitHub(loc, opts)
	default:
		return nil, fmt.Errorf("unknown source type %q", src.Type)
	}
}

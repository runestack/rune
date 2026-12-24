package cmd

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

// contextRef matches what a loose file can say about its own cast.
var contextRef = regexp.MustCompile(`\{\{\s*context:(namespace|mode)\s*\}\}`)

// releaseHome is the namespace a release belongs to, and the one for its
// resources that don't name one. fromManifest is the one in runeset.yaml, if any.
func (o *castOptions) releaseHome(fromManifest string) string {
	if o.namespaceGiven || fromManifest == "" {
		return o.namespace
	}
	return fromManifest
}

// outside lists the resources that name a namespace other than ns.
func (r *renderedRelease) outside(ns string) []string {
	var others []string
	for _, res := range r.resources {
		if its := res.Ref.Namespace; its != "" && its != ns {
			others = append(others, fmt.Sprintf("%s %s is in %s", res.Ref.ResourceType, res.Ref.Name, its))
		}
	}
	return others
}

// refuseContradiction returns an error if a resource names a namespace other
// than given, which came from -n. Picking either one would surprise somebody.
// without is where the release would be without -n.
func refuseContradiction(rcl releaseGetter, name, given, without string, r *renderedRelease) error {
	others := r.outside(given)
	if len(others) == 0 {
		return nil
	}
	rel, err := installedRelease(rcl, given, name)
	if err != nil {
		return err
	}
	advice := fmt.Sprintf("To use the file's, leave out -n. To choose it with -n, remove it from the file or use {{ context:namespace }}. "+
		"If you can't change the file, --override-namespace puts everything in %s, but references to other namespaces stay as they are", given)
	switch {
	case rel == nil:
	case !ownsOnlyIn(rel, given):
		// Its files decided that, so overriding them now would move something.
		advice = fmt.Sprintf("Release %s in %s already has resources in other namespaces. To update it, leave out -n", name, given)
		advice += r.stayIn(given, without)
	default:
		advice = fmt.Sprintf("Release %s already has its resources in %s. To keep them there, add --override-namespace. "+
			"Earlier versions of rune always did that.\nTo move them to the file's, leave out -n%s, and add --move. "+
			"That deletes the old ones, volumes included", name, given, r.stayIn(given, without))
		if without != given {
			advice += ".\nOnly leaving out -n would start a second release next to it, in " + without
		}
	}
	return fmt.Errorf("-n %s doesn't match the namespace in the file, nothing was applied:\n  - %s\n%s",
		given, strings.Join(others, "\n  - "), advice)
}

// stayIn continues "leave out -n" with what else is needed for the release to
// stay in namespace, if it would otherwise be in without.
func (r *renderedRelease) stayIn(namespace, without string) string {
	switch {
	case without == namespace:
		return ""
	case r.manifest.Namespace != "":
		return fmt.Sprintf(" and set namespace: %s in runeset.yaml", namespace)
	}
	return fmt.Sprintf(" and use a context with %s as its default namespace", namespace)
}

// ownsOnlyIn reports whether all resources of rel are in namespace, where
// earlier versions put them whatever the file said.
func ownsOnlyIn(rel *types.Release, namespace string) bool {
	for _, ref := range rel.Owns {
		if ref.Namespace != namespace {
			return false
		}
	}
	return true
}

// refuseDuplicates returns an error if two resources are the same one. Only
// one of them would be deployed, and if the release had both, the other deleted.
func (r *renderedRelease) refuseDuplicates(overridden bool) error {
	refs := make([]types.OwnerRef, 0, len(r.resources))
	for _, res := range r.resources {
		refs = append(refs, res.Ref)
	}
	twice := duplicates(refs)
	if len(twice) == 0 {
		return nil
	}
	return duplicateError(twice[0], overridden)
}

func duplicateError(ref types.OwnerRef, overridden bool) error {
	msg := fmt.Sprintf("%s %s is there twice in namespace %s", ref.ResourceType, ref.Name, ref.Namespace)
	if overridden {
		msg += " after overriding"
	}
	return fmt.Errorf("%s, and only one of them would be deployed. Give them different names or namespaces", msg)
}

// duplicates returns the refs that are there more than once.
func duplicates(refs []types.OwnerRef) []types.OwnerRef {
	var twice []types.OwnerRef
	count := map[string]int{}
	for _, ref := range refs {
		if ref.Namespace == "" {
			continue // shared, and only referenced
		}
		if count[ref.Key()]++; count[ref.Key()] == 2 {
			twice = append(twice, ref)
		}
	}
	return twice
}

// unresolvedNamespaces returns an error for each resource in cf whose namespace
// is still a template. The parser replaces those with a placeholder.
func unresolvedNamespaces(cf *types.CastFile) []string {
	var errs []string
	check := func(kind, name, namespace string) {
		if ref := cf.RestoreTemplateReferences(namespace); ref != namespace {
			errs = append(errs, fmt.Sprintf("%s %q: its namespace %s has no value. Set it with --values or --set", kind, name, ref))
		}
	}
	for i := range cf.Services {
		check("service", cf.Services[i].Name, cf.Services[i].Namespace)
	}
	for i := range cf.Secrets {
		check("secret", cf.Secrets[i].Name, cf.Secrets[i].Namespace)
	}
	for i := range cf.Configmaps {
		check("configmap", cf.Configmaps[i].Name, cf.Configmaps[i].Namespace)
	}
	for i := range cf.Volumes {
		check("volume", cf.Volumes[i].Name, cf.Volumes[i].Namespace)
	}
	return errs
}

// refuseMove returns an error if plan moves a resource to another namespace.
// That looks like a small edit to the file, but it deletes the old resource,
// volumes included.
func refuseMove(plan *client.Plan, overridden bool) error {
	moves := plan.Expected().Moves(!overridden)
	if len(moves) == 0 {
		return nil
	}
	why, keep := "", "leave out --override-namespace"
	if !overridden {
		why, keep = keepAdvice(plan)
	}
	return fmt.Errorf("%w:\n  - %s\nThe old ones would be deleted, and their data isn't moved.%s\n"+
		"To keep them where they are, %s. To move them, cast with --move",
		release.ErrMoves, strings.Join(moves, "\n  - "), why, keep)
}

// refuseKeyBlockedSecretPrune returns an error when the plan would delete a
// secret that the server flagged as refused because the master key is unusable.
// The server attaches that reason as a Note to the secret's prune change; the
// plan block above already prints it and names the secret. Mirrors refuseMove:
// the cast is not applied, the dry run exits non-zero, and the confirm is
// skipped — so a wrong key can't delete a secret the right key could open, and
// a missing key can't leave the release changed with the secret stranded.
func refuseKeyBlockedSecretPrune(plan *client.Plan) error {
	var secrets []string
	for _, ch := range plan.Changes {
		if ch.Action != "prune" || ch.ResourceType != "secret" {
			continue
		}
		for _, n := range ch.Notes {
			if strings.Contains(n, types.SecretKeyUnusableNote) {
				secrets = append(secrets, ch.Namespace+"/"+ch.Name)
				break
			}
		}
	}
	if len(secrets) == 0 {
		return nil
	}
	return fmt.Errorf("this would delete secret(s) %s while the secret master key is unusable, so nothing was applied.\n"+
		"Restore the key, or delete those secrets by name first, then cast again",
		strings.Join(secrets, ", "))
}

// keepAdvice says how to cast without moving anything, and why it may be needed.
func keepAdvice(plan *client.Plan) (why, keep string) {
	for _, ch := range plan.Changes {
		// Something is there because a file said so, and overriding would move it.
		if (ch.Action == "prune" || ch.Action == "update") && ch.Namespace != plan.Namespace {
			return "", "change the namespace in the file back"
		}
	}
	return " Earlier versions of rune ignored the namespace in the file, so it may never have been used.",
		fmt.Sprintf("cast with -n %s --override-namespace, or change the namespace in the file", plan.Namespace)
}

// refuseSecondRelease returns an error if the namespace in runeset.yaml would
// start a new release next to one of the same name in usual, where the release
// would be without it. Versions that ignored runeset.yaml put it there.
func refuseSecondRelease(rcl releaseGetter, name, usual string, r *renderedRelease) error {
	home := r.namespace
	if home == usual {
		return nil
	}
	here, err := installedRelease(rcl, home, name)
	denied := errors.Is(err, client.ErrPermissionDenied)
	if here != nil || (err != nil && !denied) {
		return err
	}
	there, thereErr := installedRelease(rcl, usual, name)
	update := "cast with -n " + usual
	if len(r.outside(usual)) > 0 {
		update += " --override-namespace"
		if there != nil && !ownsOnlyIn(there, usual) {
			update = "take the namespace out of runeset.yaml again, as overriding it would move resources"
		}
	}
	if denied {
		return fmt.Errorf("runeset.yaml puts release %s in namespace %s: %w.\n"+
			"Earlier versions of rune ignored that namespace. To use %s, %s", name, home, err, usual, update)
	}
	if errors.Is(thereErr, client.ErrPermissionDenied) {
		return nil // a token for home only
	}
	if there == nil {
		return thereErr
	}
	return fmt.Errorf("runeset.yaml puts release %[1]s in namespace %[2]s, but it is already in %[3]s, nothing was applied.\n"+
		"Casting now would start a second release and leave the first one running. "+
		"Earlier versions of rune ignored the namespace in runeset.yaml.\n"+
		"To update the one in %[3]s, %[4]s. To have both, cast with another --release name. "+
		"To start over in %[2]s, run 'rune release uninstall %[1]s -n %[3]s' first, which deletes its resources, volumes included",
		name, home, usual, update)
}

// secondCopyWarning says that a cast with -n starts a copy of resources that the
// release already has where the cast would be without -n, or is "". It only means
// resources that the files put in that namespace: versions that ignored the files
// put them in the other one. Whatever can't be read is left out.
func secondCopyWarning(rcl releaseGetter, name, given, usual string, r *renderedRelease, withoutN func() (*renderedRelease, error)) string {
	if here, err := installedRelease(rcl, given, name); here != nil || err != nil {
		return ""
	}
	without := utils.PickFirstNonEmpty(r.manifest.Namespace, usual)
	for _, home := range slices.Compact([]string{without, usual}) {
		there, err := installedRelease(rcl, home, name)
		if err != nil || there == nil {
			continue
		}
		twice := r.alsoIn(there, withoutN)
		if len(twice) == 0 {
			continue
		}
		update := fmt.Sprintf("cast with -n %s --override-namespace", home)
		if !ownsOnlyIn(there, home) {
			update = "leave out -n" + r.stayIn(home, without)
		}
		return fmt.Sprintf("release %s in %s already has %s. This cast starts a second copy in %s, and the first one stays as it is. "+
			"To update the first one instead, %s. Earlier versions of rune ignored the namespace in the file",
			name, home, strings.Join(twice, ", "), given, update)
	}
	return ""
}

// alsoIn lists the resources of r that rel has in another namespace, if r's files
// name theirs. withoutN renders them without -n, which shows that.
func (r *renderedRelease) alsoIn(rel *types.Release, withoutN func() (*renderedRelease, error)) []string {
	has := map[string]bool{}
	for _, ref := range rel.Owns {
		has[string(ref.ResourceType)+" "+ref.Name] = true
	}
	var same []types.OwnerRef
	for _, res := range r.resources {
		if has[string(res.Ref.ResourceType)+" "+res.Ref.Name] && !slices.Contains(rel.Owns, res.Ref) {
			same = append(same, res.Ref)
		}
	}
	if len(same) == 0 {
		return nil
	}
	other, err := withoutN()
	if err != nil {
		return nil
	}
	var twice []string
	for _, ref := range same {
		if slices.ContainsFunc(other.resources, func(res release.DesiredResource) bool { return res.Ref == ref }) {
			twice = append(twice, fmt.Sprintf("%s %s", ref.ResourceType, ref.Name))
		}
	}
	return twice
}

// explainDenied adds to a permission error that the file's namespaces may be
// the cause, as earlier versions put everything in usual.
func explainDenied(err error, usual string, r *renderedRelease) error {
	if !errors.Is(err, client.ErrPermissionDenied) || len(r.outside(usual)) == 0 {
		return err
	}
	return fmt.Errorf("%w.\nThe file names other namespaces than %[2]s, which earlier versions of rune ignored. "+
		"To put everything in %[2]s, cast with -n %[2]s --override-namespace", err, usual)
}

type releaseGetter interface {
	GetRelease(namespace, name string) (*types.Release, error)
}

// installedRelease returns nil if there is no such release or it was uninstalled.
func installedRelease(rcl releaseGetter, namespace, name string) (*types.Release, error) {
	rel, err := rcl.GetRelease(namespace, name)
	if errors.Is(err, client.ErrNotFound) {
		return nil, nil
	}
	if err != nil || rel.Status == types.ReleaseStatusUninstalled {
		return nil, err
	}
	return rel, nil
}

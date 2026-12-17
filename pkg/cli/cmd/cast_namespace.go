package cmd

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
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
func refuseContradiction(rcl releaseGetter, name, given string, r *renderedRelease) error {
	others := r.outside(given)
	if len(others) == 0 {
		return nil
	}
	advice := fmt.Sprintf("To use the file's, leave out -n. To put everything in %s, add --override-namespace", given)
	// Only to give better advice, so it doesn't matter why it isn't found.
	if there, _ := releaseInstalled(rcl, given, name); there {
		advice = fmt.Sprintf("Release %[1]s is already in %[2]s. To keep its resources there, add --override-namespace. "+
			"Earlier versions of rune always did that.\nLeaving out -n would start a second release next to it", name, given)
	}
	return fmt.Errorf("-n %s doesn't match the namespace in the file, nothing was applied:\n  - %s\n%s",
		given, strings.Join(others, "\n  - "), advice)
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

// movedResources lists what plan replaces with a resource of the same name in
// another namespace.
func movedResources(plan *client.Plan) []string {
	from := map[string]string{}
	for _, ch := range plan.Changes {
		if ch.Action == "prune" {
			from[ch.ResourceType+" "+ch.Name] = ch.Namespace
		}
	}
	var moves []string
	for _, ch := range plan.Changes {
		if ch.Action != "create" && ch.Action != "adopt" {
			continue
		}
		if old, ok := from[ch.ResourceType+" "+ch.Name]; ok {
			moves = append(moves, fmt.Sprintf("%s %s: %s → %s", ch.ResourceType, ch.Name, old, ch.Namespace))
		}
	}
	return moves
}

// refuseMove returns an error if plan moves a resource to another namespace.
// That looks like a small edit to the file, but it deletes the old resource,
// volumes included.
func refuseMove(plan *client.Plan) error {
	moves := movedResources(plan)
	if len(moves) == 0 {
		return nil
	}
	return fmt.Errorf("this would move resources to another namespace, nothing was applied:\n  - %s\n"+
		"The old ones would be deleted, and their data isn't moved. Earlier versions of rune ignored the namespace "+
		"in the file, so it may never have been used.\n"+
		"To keep them where they are, %s. To move them, cast with --move",
		strings.Join(moves, "\n  - "), keepAdvice(plan))
}

// keepAdvice says how to cast without moving anything.
func keepAdvice(plan *client.Plan) string {
	for _, ch := range plan.Changes {
		// Overriding would move these.
		if (ch.Action == "prune" || ch.Action == "update") && ch.Namespace != plan.Namespace {
			return "change the namespace in the file"
		}
	}
	return fmt.Sprintf("cast with -n %s --override-namespace, or change the namespace in the file", plan.Namespace)
}

// refuseSecondRelease returns an error if the namespace in runeset.yaml would
// start a new release next to one of the same name in usual, where the release
// would be without it. Versions that ignored runeset.yaml put it there.
func refuseSecondRelease(rcl releaseGetter, name, usual string, r *renderedRelease) error {
	home := r.namespace
	if home == usual {
		return nil
	}
	update := "-n " + usual
	if len(r.outside(usual)) > 0 {
		update += " --override-namespace"
	}
	found, err := releaseInstalled(rcl, home, name)
	if errors.Is(err, client.ErrPermissionDenied) {
		return fmt.Errorf("runeset.yaml puts release %s in namespace %s: %w.\n"+
			"Earlier versions of rune ignored that namespace. To cast to %s, use %s", name, home, err, usual, update)
	}
	if err != nil || found {
		return err
	}
	found, err = releaseInstalled(rcl, usual, name)
	if errors.Is(err, client.ErrPermissionDenied) {
		return nil // a token for home only
	}
	if err != nil || !found {
		return err
	}
	return fmt.Errorf("runeset.yaml puts release %[1]s in namespace %[2]s, but it is already in %[3]s, nothing was applied.\n"+
		"Earlier versions of rune ignored that namespace. Casting now would start a second release and leave the first one running.\n"+
		"To update the one in %[3]s, cast with %[4]s. To have both, cast with another --release name. "+
		"To start over in %[2]s, run 'rune release uninstall %[1]s -n %[3]s' first, which deletes its resources, volumes included",
		name, home, usual, update)
}

type releaseGetter interface {
	GetRelease(namespace, name string) (*types.Release, error)
}

func releaseInstalled(rcl releaseGetter, namespace, name string) (bool, error) {
	rel, err := rcl.GetRelease(namespace, name)
	if errors.Is(err, client.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rel.Status != types.ReleaseStatusUninstalled, nil
}

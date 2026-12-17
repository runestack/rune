package cmd

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
)

// contextRef matches a reference to the cast's own context, such as {{ context:namespace }}.
var contextRef = regexp.MustCompile(`\{\{\s*context:`)

// releaseHome is the namespace a release belongs to, and the one for its
// resources that don't name one. fromManifest is the one in runeset.yaml, if any.
func (o *castOptions) releaseHome(fromManifest string) string {
	if o.namespaceGiven || fromManifest == "" {
		return o.namespace
	}
	return fromManifest
}

// allIn returns an error if a resource names a namespace other than given,
// which came from -n. Picking either one would surprise somebody.
func (r *renderedRelease) allIn(given string) error {
	var others []string
	for _, res := range r.resources {
		if ns := res.Ref.Namespace; ns != "" && ns != given {
			others = append(others, fmt.Sprintf("%s %s is in %s", res.Ref.ResourceType, res.Ref.Name, ns))
		}
	}
	if len(others) == 0 {
		return nil
	}
	return fmt.Errorf("-n %s doesn't match the namespace in the file, nothing was applied:\n  - %s\n"+
		"Leave out -n to use the file's. To choose it with -n, remove it from the file or use {{ context:namespace }}",
		given, strings.Join(others, "\n  - "))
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
		"To keep them where they are, change the namespace in the file. To move them, cast with --move",
		strings.Join(moves, "\n  - "))
}

// refuseSecondRelease returns an error if the namespace in runeset.yaml would
// start a new release next to one of the same name in usual, where the release
// would be without it. Versions that ignored runeset.yaml put it there.
func refuseSecondRelease(rcl releaseGetter, name, usual, home string) error {
	if home == usual {
		return nil
	}
	if found, err := releaseInstalled(rcl, home, name); err != nil || found {
		return err
	}
	found, err := releaseInstalled(rcl, usual, name)
	if errors.Is(err, client.ErrPermissionDenied) {
		return nil // a token for home only
	}
	if err != nil || !found {
		return err
	}
	return fmt.Errorf("runeset.yaml puts release %[1]s in namespace %[2]s, but it is already in %[3]s, nothing was applied.\n"+
		"Earlier versions of rune ignored that namespace. Casting now would start a second release and leave the first one running.\n"+
		"To update the one in %[3]s, cast with -n %[3]s. To have both, cast with another --release name. "+
		"To start over in %[2]s, run 'rune release uninstall %[1]s -n %[3]s' first, which deletes its resources, volumes included", name, home, usual)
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

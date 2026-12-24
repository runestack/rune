package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

const everyKind = `
service: {name: web, %[1]s image: "nginx:1", scale: 1}
secret: {name: creds, %[1]s data: {k: v}}
configmap: {name: conf, %[1]s data: {k: v}}
volume: {name: data, %[1]s storageClassName: local, size: 1Gi}
---
services: [{name: web2, %[1]s image: "nginx:1", scale: 1}]
secrets: [{name: creds2, %[1]s data: {k: v}}]
configmaps: [{name: conf2, %[1]s data: {k: v}}]
volumes: [{name: data2, %[1]s storageClassName: local, size: 1Gi}]
`

// renderIn renders a castfile, or a runeset of it if manifest isn't empty.
func renderIn(t *testing.T, manifest, cast string, opts *castOptions) (*renderedRelease, error) {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "app.yaml")
	if manifest != "" {
		require.NoError(t, os.Mkdir(filepath.Join(dir, "casts"), 0o755))
		writeFile(t, filepath.Join(dir, "runeset.yaml"), manifest)
		source = filepath.Join(dir, "casts", "app.yaml")
	}
	writeFile(t, source, cast)
	if manifest != "" {
		source = dir
	}
	rc, err := resolveCastSource([]string{source}, opts)
	require.NoError(t, err)
	return renderResolvedCast(rc, opts)
}

func TestCastNamespace_WhichWins(t *testing.T) {
	const plain, withNS = "name: app\nversion: 1.0.0\n", "name: app\nversion: 1.0.0\nnamespace: manifest\n"
	for name, tc := range map[string]struct {
		manifest, written string
		given             bool
		home, resources   string
	}{
		"the file over the context":          {"", "namespace: file,", false, "usual", "file"},
		"the context without one":            {"", "", false, "usual", "usual"},
		"the file over runeset.yaml":         {withNS, "namespace: file,", false, "manifest", "file"},
		"runeset.yaml over the context":      {withNS, "", false, "manifest", "manifest"},
		"-n over runeset.yaml":               {withNS, "", true, "usual", "usual"},
		"a runeset without one":              {plain, "", false, "usual", "usual"},
		"a template in a loose file":         {"", `namespace: "{{ context:namespace }}",`, true, "usual", "usual"},
		"a template in a runeset":            {withNS, `namespace: "{{ context:namespace }}",`, false, "manifest", "manifest"},
		"a template in a runeset, with a -n": {withNS, `namespace: "{{ context:namespace }}",`, true, "usual", "usual"},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := renderIn(t, tc.manifest, fmt.Sprintf(everyKind, tc.written), optsNS("usual", &castOptions{releaseName: "app", namespaceGiven: tc.given}))
			require.NoError(t, err)
			require.Equal(t, tc.home, r.namespace)
			require.Len(t, r.resources, 8)
			for _, res := range r.resources {
				require.Equal(t, tc.resources, res.Ref.Namespace, res.Ref.Name)
			}
			require.NoError(t, r.lint())
			if tc.given {
				require.Empty(t, r.outside("usual"))
			}
		})
	}
}

func TestCastNamespace_SameNameInTwo(t *testing.T) {
	r, err := renderIn(t, "", `services:
  - {name: web, namespace: a, image: "nginx:1", scale: 1}
  - {name: web, namespace: b, image: "nginx:2", scale: 1}
`, optsNS("usual", &castOptions{releaseName: "app"}))
	require.NoError(t, err)
	require.Len(t, r.payloads.services, 2)
}

func TestCastNamespace_FlagContradictsFile(t *testing.T) {
	cast := fmt.Sprintf(everyKind, "namespace: prod,") + "\n---\nstorageclass: {name: fast, driver: local}\n"
	opts := optsNS("staging", &castOptions{releaseName: "app", namespaceGiven: true})
	r, err := renderIn(t, "", cast, opts)
	require.NoError(t, err)
	err = refuseContradiction(fakeReleases{}, "app", "staging", "default", r)
	for _, want := range []string{"-n staging", "service web is in prod", "volume data2 is in prod", "nothing was applied", "leave out -n"} {
		require.ErrorContains(t, err, want)
	}
	require.NotContains(t, err.Error(), "fast", "a storage class has no namespace")
	require.NoError(t, refuseContradiction(fakeReleases{}, "app", "prod", "default", r))

	before := fakeReleases{"staging": owning("staging", "staging")}
	err = refuseContradiction(before, "app", "staging", "default", r)
	require.ErrorContains(t, err, "add --override-namespace")
	require.ErrorContains(t, err, "Only leaving out -n would start a second release next to it, in default")
	require.ErrorContains(t, err, "leave out -n and use a context with staging as its default namespace, and add --move")
	require.NotContains(t, refuseContradiction(before, "app", "staging", "staging", r).Error(), "second release")
	mixed := fakeReleases{"staging": owning("staging", "prod")}
	err = refuseContradiction(mixed, "app", "staging", "staging", r)
	require.True(t, strings.HasSuffix(err.Error(), "To update it, leave out -n"), err)
	err = refuseContradiction(mixed, "app", "staging", "default", r)
	require.ErrorContains(t, err, "leave out -n and use a context with staging as its default namespace")
	require.NotContains(t, err.Error(), "--override-namespace")
	require.ErrorContains(t, refuseContradiction(fakeReleases{"staging": errors.New("gone")}, "app", "staging", "default", r), "gone")

	opts.overrideNamespace = true
	r, err = renderIn(t, "", cast, opts)
	require.NoError(t, err)
	require.NoError(t, refuseContradiction(fakeReleases{}, "app", "staging", "default", r))
	require.Len(t, r.resources, 9)
}

// owning is a release with a resource in each of namespaces.
func owning(namespaces ...string) *types.Release {
	rel := &types.Release{Status: types.ReleaseStatusDeployed}
	for _, ns := range namespaces {
		rel.Owns = append(rel.Owns, types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: ns, Name: "data"})
	}
	return rel
}

func TestRefuseContradiction_RunesetNamespace(t *testing.T) {
	r, err := renderIn(t, "name: app\nversion: 1.0.0\nnamespace: demo\n", fmt.Sprintf(everyKind, "namespace: prod,"),
		optsNS("staging", &castOptions{namespaceGiven: true}))
	require.NoError(t, err)
	err = refuseContradiction(fakeReleases{"staging": owning("staging", "prod")}, "app", "staging", "demo", r)
	require.ErrorContains(t, err, "leave out -n and set namespace: staging in runeset.yaml")
}

func TestRefuseDuplicates(t *testing.T) {
	twins := `volumes:
  - {name: data, storageClassName: fast, size: 1Gi}
  - {name: data, namespace: b, storageClassName: fast, size: 2Gi}
storageclass: {name: fast, driver: local}
---
storageclass: {name: fast, driver: local}
`
	for name, tc := range map[string]struct {
		opts castOptions
		want string
	}{
		"other namespaces": {castOptions{}, ""},
		"after -n":         {castOptions{namespaceGiven: true}, "volume data is there twice in namespace b, and"},
		"after overriding": {castOptions{namespaceGiven: true, overrideNamespace: true}, "in namespace b after overriding"},
	} {
		t.Run(name, func(t *testing.T) {
			ns := "a"
			if tc.opts.namespaceGiven {
				ns = "b"
			}
			tc.opts.releaseName = "app"
			r, err := renderIn(t, "", twins, optsNS(ns, &tc.opts))
			require.NoError(t, err, "a rollback renders what an earlier version deployed")
			require.Len(t, r.resources, 4)
			err = r.refuseDuplicates(tc.opts.overrideNamespace)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestExplainDenied(t *testing.T) {
	r, err := renderIn(t, "", fmt.Sprintf(everyKind, "namespace: demo,"), optsNS("default", &castOptions{releaseName: "app"}))
	require.NoError(t, err)
	denied := fmt.Errorf("%w: no", client.ErrPermissionDenied)
	err = explainDenied(denied, "default", r)
	require.ErrorIs(t, err, client.ErrPermissionDenied)
	require.ErrorContains(t, err, "cast with -n default --override-namespace")
	require.Equal(t, denied, explainDenied(denied, "demo", r))
	other := errors.New("other")
	require.Equal(t, other, explainDenied(other, "default", r))
}

func TestCastNamespace_InvalidInRuneset(t *testing.T) {
	r, err := renderIn(t, "name: app\nversion: 1.0.0\nnamespace: My_NS\n", fmt.Sprintf(everyKind, "namespace: prod,"), optsNS("usual", &castOptions{}))
	require.NoError(t, err)
	require.ErrorContains(t, r.lint(), `the release's namespace "My_NS" is invalid`)
}

func TestLooseFile_OnlyContextIsFilledIn(t *testing.T) {
	out, err := renderCastFileBytes("f.yaml", []byte("a: {{ context:namespace }}\n\nb: {{context:mode}} {{secret:x/y}}\n"), nil, "prod", "apply")
	require.NoError(t, err)
	require.Equal(t, "a: prod\n\nb: apply {{secret:x/y}}\n", string(out))
}

func TestCastNamespace_UnresolvedTemplate(t *testing.T) {
	_, err := renderIn(t, "", fmt.Sprintf(everyKind, `namespace: "{{ values:ns }}",`), optsNS("usual", &castOptions{releaseName: "app"}))
	for _, want := range []string{`service "web"`, `secret "creds2"`, `configmap "conf"`, `volume "data"`, "{{ values:ns }}", "--set"} {
		require.ErrorContains(t, err, want)
	}
}

func TestRefuseMove(t *testing.T) {
	change := func(action, kind, ns, name string) client.PlannedChange {
		return client.PlannedChange{Action: action, ResourceType: kind, Namespace: ns, Name: name}
	}
	old := change("prune", "volume", "default", "data")
	for _, action := range []string{"create", "adopt"} {
		err := refuseMove(&client.Plan{Changes: []client.PlannedChange{change(action, "volume", "prod", "data"), old}}, false)
		require.ErrorContains(t, err, "volume data: default → prod")
		require.ErrorContains(t, err, "--move")
	}
	in := func(home string, changes ...client.PlannedChange) error {
		return refuseMove(&client.Plan{Namespace: home, Changes: append(changes, change("create", "volume", "prod", "data"), old)}, false)
	}
	require.ErrorContains(t, in("default"), "cast with -n default --override-namespace")
	require.NotContains(t, in("home").Error(), "--override-namespace", "the old one isn't in the release's namespace")
	require.NotContains(t, in("default", change("update", "service", "x", "y")).Error(), "--override-namespace", "it would move y")
	for name, other := range map[string]client.PlannedChange{
		"another name":     change("create", "volume", "prod", "other"),
		"another kind":     change("create", "service", "prod", "data"),
		"it already was":   change("update", "volume", "prod", "data"),
		"nothing new":      change("update", "volume", "prod", "x"),
		"only a reference": change("reference", "volume", "prod", "data"),
	} {
		require.NoError(t, refuseMove(&client.Plan{Changes: []client.PlannedChange{other, old}}, false), name)
	}
	err := refuseMove(&client.Plan{Namespace: "prod", Changes: []client.PlannedChange{change("update", "volume", "prod", "data"), old}}, true)
	require.ErrorContains(t, err, "leave out --override-namespace")
}

type fakeReleases map[string]any

func (f fakeReleases) GetRelease(namespace, _ string) (*types.Release, error) {
	switch v := f[namespace].(type) {
	case error:
		return nil, v
	case types.ReleaseStatus:
		return &types.Release{Status: v}, nil
	case *types.Release:
		return v, nil
	}
	return nil, fmt.Errorf("release %w", client.ErrNotFound)
}

func TestRefuseSecondRelease(t *testing.T) {
	const there = types.ReleaseStatusDeployed
	broken := fmt.Errorf("server gone")
	for name, tc := range map[string]struct {
		releases fakeReleases
		home     string
		want     string
	}{
		"first cast":                    {fakeReleases{}, "demo", ""},
		"only in the usual namespace":   {fakeReleases{"default": there}, "demo", "already in default"},
		"same namespace":                {fakeReleases{"default": there}, "default", ""},
		"already in the runeset's":      {fakeReleases{"default": there, "demo": there}, "demo", ""},
		"the usual one was uninstalled": {fakeReleases{"default": types.ReleaseStatusUninstalled}, "demo", ""},
		"not allowed to look":           {fakeReleases{"default": fmt.Errorf("%w", client.ErrPermissionDenied)}, "demo", ""},
		"can't tell":                    {fakeReleases{"default": broken}, "demo", "server gone"},
		"only allowed in the usual one": {fakeReleases{"demo": fmt.Errorf("%w", client.ErrPermissionDenied)}, "demo", "cast with -n default"},
	} {
		t.Run(name, func(t *testing.T) {
			err := refuseSecondRelease(tc.releases, "app", "default", &renderedRelease{namespace: tc.home})
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestRefuseSecondRelease_Advice(t *testing.T) {
	r, err := renderIn(t, "name: app\nversion: 1.0.0\nnamespace: demo\n", fmt.Sprintf(everyKind, "namespace: demo,"), optsNS("default", &castOptions{}))
	require.NoError(t, err)
	err = refuseSecondRelease(fakeReleases{"default": owning("default")}, "app", "default", r)
	require.ErrorContains(t, err, "cast with -n default --override-namespace")
	err = refuseSecondRelease(fakeReleases{"default": owning("default", "demo")}, "app", "default", r)
	require.ErrorContains(t, err, "take the namespace out of runeset.yaml", "its files already put something elsewhere")
}

func TestSecondCopyWarning(t *testing.T) {
	const plain, withNS = "name: app\nversion: 1.0.0\n", "name: app\nversion: 1.0.0\nnamespace: prod\n"
	const inProd, unnamed, template = "namespace: prod,", "", `namespace: "{{ context:namespace }}",`
	const both = " already has volume data. This cast starts a second copy in prod, and the first one stays as it is. To update the first one instead, "
	const update = "release app in default" + both + "cast with -n default --override-namespace. Earlier versions"
	before := fakeReleases{"default": owning("default")}
	denied := fmt.Errorf("%w", client.ErrPermissionDenied)
	for name, tc := range map[string]struct {
		manifest, written string
		releases          fakeReleases
		want              string
	}{
		"the file names it":              {"", inProd, before, update},
		"a file in a runeset names it":   {plain, inProd, before, update},
		"runeset.yaml names it":          {withNS, unnamed, before, update},
		"where runeset.yaml would be":    {"name: app\nversion: 1.0.0\nnamespace: demo\n", inProd, fakeReleases{"demo": owning("demo")}, "release app in demo" + both + "cast with -n demo --override-namespace"},
		"its files put others elsewhere": {"", inProd, fakeReleases{"default": owning("default", "x")}, "release app in default" + both + "leave out -n. Earlier"},
		"only -n names it":               {"", unnamed, before, ""},
		"a template takes it from -n":    {"", template, before, ""},
		"no other release":               {"", inProd, fakeReleases{}, ""},
		"the other was uninstalled":      {"", inProd, fakeReleases{"default": types.ReleaseStatusUninstalled}, ""},
		"the other has other resources":  {"", inProd, fakeReleases{"default": types.ReleaseStatusDeployed}, ""},
		"the other has this very one":    {"", inProd, fakeReleases{"default": owning("prod")}, ""},
		"an update":                      {"", inProd, fakeReleases{"default": owning("default"), "prod": owning("prod")}, ""},
		"may not read the other":         {"", inProd, fakeReleases{"default": denied}, ""},
		"may not read this one":          {"", inProd, fakeReleases{"default": owning("default"), "prod": denied}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			render := func(opts *castOptions) (*renderedRelease, error) {
				return renderIn(t, tc.manifest, fmt.Sprintf(everyKind, tc.written), opts)
			}
			r, err := render(optsNS("prod", &castOptions{releaseName: "app", namespaceGiven: true}))
			require.NoError(t, err)
			got := secondCopyWarning(tc.releases, "app", "prod", "default", r, func() (*renderedRelease, error) {
				return render(optsNS("default", &castOptions{releaseName: "app"}))
			})
			if tc.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, tc.want)
			require.Empty(t, secondCopyWarning(tc.releases, "app", "prod", "default", r, func() (*renderedRelease, error) { return nil, errors.New("gone") }))
		})
	}
}

func TestSameContents_ComparesNamespaces(t *testing.T) {
	rev := func(digest string, namespaces ...string) releaseRevision {
		rel := owning(namespaces...)
		rel.RenderedDigest = digest
		return releaseRevision{final: rel, intent: rel}
	}
	require.True(t, sameContents(rev("d", "a", "b"), rev("d", "b", "a")))
	require.False(t, sameContents(rev("d", "a"), rev("d", "b")))
	require.False(t, sameContents(rev("d", "a"), rev("d", "a", "b")))
	require.False(t, sameContents(rev("d", "a"), rev("e", "a")))
	require.False(t, sameContents(rev("", "a"), rev("", "a")))
}

func TestCast_OverrideNamespaceNeedsN(t *testing.T) {
	cmd := newCastCmd()
	cmd.SetArgs([]string{"nothing.yaml", "--override-namespace"})
	require.ErrorContains(t, cmd.Execute(), "--override-namespace needs -n")
}

// The server can't see how the namespaces were chosen, so it's told.
func TestToReleaseSpec_Namespaces(t *testing.T) {
	r := &renderedRelease{}
	spec := r.toReleaseSpec("app", types.ReleaseSource{}, &castOptions{})
	require.True(t, spec.FileNamespaces)
	require.False(t, spec.Move)
	spec = r.toReleaseSpec("app", types.ReleaseSource{}, &castOptions{overrideNamespace: true, move: true})
	require.False(t, spec.FileNamespaces)
	require.True(t, spec.Move)
}

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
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
				require.NoError(t, r.allIn("usual"))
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
	r, err := renderIn(t, "", fmt.Sprintf(everyKind, "namespace: prod,")+"\n---\nstorageclass: {name: fast, driver: local}\n",
		optsNS("staging", &castOptions{releaseName: "app", namespaceGiven: true}))
	require.NoError(t, err)
	err = r.allIn("staging")
	for _, want := range []string{"-n staging", "service web is in prod", "volume data2 is in prod", "nothing was applied"} {
		require.ErrorContains(t, err, want)
	}
	require.NotContains(t, err.Error(), "fast", "a storage class has no namespace")
	require.NoError(t, r.allIn("prod"))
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
		err := refuseMove(&client.Plan{Changes: []client.PlannedChange{change(action, "volume", "prod", "data"), old}})
		require.ErrorContains(t, err, "volume data: default → prod")
		require.ErrorContains(t, err, "--move")
	}
	for name, other := range map[string]client.PlannedChange{
		"another name":     change("create", "volume", "prod", "other"),
		"another kind":     change("create", "service", "prod", "data"),
		"it already was":   change("update", "volume", "prod", "data"),
		"nothing new":      change("update", "volume", "prod", "x"),
		"only a reference": change("reference", "volume", "prod", "data"),
	} {
		require.NoError(t, refuseMove(&client.Plan{Changes: []client.PlannedChange{other, old}}), name)
	}
}

type fakeReleases map[string]any

func (f fakeReleases) GetRelease(namespace, _ string) (*types.Release, error) {
	switch v := f[namespace].(type) {
	case error:
		return nil, v
	case types.ReleaseStatus:
		return &types.Release{Status: v}, nil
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
	} {
		t.Run(name, func(t *testing.T) {
			err := refuseSecondRelease(tc.releases, "app", "default", tc.home)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fatih/color"
	"github.com/stretchr/testify/require"
)

// lintAll lints paths and returns the messages by file, relative to dir.
func lintAll(t *testing.T, dir string, files []string, opts *castOptions) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	units, _ := lintUnits(files, opts)
	for _, unit := range units {
		rel, err := filepath.Rel(dir, unit.path)
		require.NoError(t, err)
		formatter, _, err := unit.lint()
		require.NoError(t, err)
		got[rel] = []string{}
		for _, e := range formatter.Errors {
			got[rel] = append(got[rel], e.Message)
		}
	}
	return got
}

func writeTree(t *testing.T, dir string, tree map[string]string) (paths []string) {
	t.Helper()
	for name, body := range tree {
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		writeFile(t, p, body)
		paths = append(paths, p)
	}
	return paths
}

const lintWeb = "service:\n  name: web\n  image: \"{{ values:image }}\"\n  scale: 1\n"

func TestLintRuneset_Example(t *testing.T) {
	root := "../../../examples/runesets/example-app"
	got := lintAll(t, root, []string{root + "/runeset.yaml"}, &castOptions{})
	require.Equal(t, map[string][]string{
		"runeset.yaml": {}, "casts/api.service.yaml": {}, "casts/configmap.yaml": {},
		"casts/frontend.service.yaml": {}, "casts/secret.yaml": {},
	}, got)
}

func TestLintRuneset_ReportsEveryCast(t *testing.T) {
	dir := t.TempDir()
	files := writeTree(t, dir, map[string]string{
		"runeset.yaml":        "name: app\nversion: 1.0.0\n",
		"values/values.yaml":  "image: nginx\nnothing:\n",
		"casts/web.yaml":      lintWeb,
		"casts/missing.yaml":  "service:\n  name: {{ values:name }}\n  image: x\n  scale: 1\n",
		"casts/noimage.yaml":  "\nservice:\n  name: {{ context:releaseName }}-x\n  scale: 1\n",
		"casts/badname.yaml":  "configmap:\n  name: Bad_{{ values:image }}\n  data: {a: b}\n",
		"casts/notyaml.yaml":  "service: [\n",
		"casts/nullvalue.yml": "secret:\n  name: s\n  data:\n    a: {{ values:nothing }}\n",
	})
	got := lintAll(t, dir, files, &castOptions{})
	require.Len(t, got, 7, "the runeset and its casts, but not its values")
	require.Empty(t, got["runeset.yaml"])
	require.Empty(t, got["casts/web.yaml"])
	for cast, want := range map[string]string{
		"missing.yaml":  "missing values:name. Give it a default, or pass it with --values or --set",
		"noimage.yaml":  `Service "app-x"`,
		"badname.yaml":  "Bad_nginx",
		"notyaml.yaml":  "(in the rendered cast",
		"nullvalue.yml": "must be string",
	} {
		require.Len(t, got["casts/"+cast], 1, cast)
		require.Contains(t, got["casts/"+cast][0], want)
	}

	require.Contains(t, got["casts/noimage.yaml"][0], "at line 2")
	require.Contains(t, got["casts/noimage.yaml"][0], "(in the rendered cast")

	values := filepath.Join(t.TempDir(), "v.yaml")
	writeFile(t, values, "nothing: something\n")
	got = lintAll(t, dir, files, &castOptions{valuesFiles: []string{values}, setValues: []string{"name=n"}})
	require.Empty(t, got["casts/missing.yaml"])
	require.Empty(t, got["casts/nullvalue.yml"])
}

func TestLintRuneset_Duplicates(t *testing.T) {
	configmap := func(name, namespace string) string {
		return "configmap:\n  name: " + name + "\n  namespace: " + namespace + "\n  data: {a: b}\n"
	}
	dir := t.TempDir()
	files := writeTree(t, dir, map[string]string{
		"runeset.yaml":     "name: app\nversion: 1.0.0\nnamespace: prod\n",
		"casts/a.yaml":     "configmap:\n  name: c\n  data: {a: b}\n",
		"casts/b.yaml":     configmap("c", "staging"),
		"casts/c.yaml":     configmap("c", "prod"),
		"casts/d.yaml":     configmap("d", "prod"),
		"casts/e.yaml":     configmap("e", "prod") + "---\n" + configmap("e", "prod"),
		"casts/other.yaml": "secret:\n  name: c\n  data: {a: b}\n",
	})
	// Twice, as the second run must not remember the first.
	for range 2 {
		got := lintAll(t, dir, files, &castOptions{})
		for cast, errs := range got {
			if cast != "casts/c.yaml" && cast != "casts/e.yaml" {
				require.Empty(t, errs, cast)
			}
		}
		require.Len(t, got["casts/c.yaml"], 1)
		require.Contains(t, got["casts/c.yaml"][0], "configmap c is there twice in namespace prod")
		require.Len(t, got["casts/e.yaml"], 1)
	}
}

// Without a namespace in runeset.yaml, lint can't know where a cast puts what
// names none. So it warns if two resources are the same one only in its guess.
func TestLintRuneset_AssumedNamespace(t *testing.T) {
	const none = "configmap:\n  name: c\n  data: {a: b}\n"
	in := func(namespace string) string { return none + "  namespace: " + namespace + "\n" }
	for name, tc := range map[string]struct {
		manifest string
		casts    []string
		fails    int // the cast with the error, from 1
		warns    bool
	}{
		"one names default":          {"", []string{none, in("default"), "configmap:\n  name: d\n  data: {a: b}\n"}, 0, true},
		"the other way round":        {"", []string{in("default"), none}, 0, true},
		"in one file":                {"", []string{none + "---\n" + in("default")}, 0, true},
		"by the context":             {"", []string{in(`"{{context:namespace}}"`), in("default")}, 0, true},
		"by a value":                 {"", []string{in(`"{{values:ns}}"`), in("default")}, 0, true},
		"both name default":          {"", []string{in("default"), in("default")}, 2, false},
		"none names one":             {"", []string{none, none}, 2, false},
		"a third is certain":         {"", []string{none, in("default"), none}, 3, true},
		"another one is certain too": {"", []string{none, in("staging"), in("default") + "---\n" + in("staging")}, 3, false},
		"set in runeset.yaml":        {"namespace: default\n", []string{none, in("default")}, 2, false},
		"not the same":               {"", []string{none, in("staging")}, 0, false},
		"both from the context":      {"", []string{in(`"{{context:namespace}}-db"`), in(`"{{context:namespace}}-db"`)}, 2, false},
		"one from the context":       {"", []string{in(`"{{context:namespace}}-db"`), in("default-db")}, 0, true},
		"names from the context":     {"", []string{strings.Replace(none, "c\n", "\"c-{{context:namespace}}\"\n", 1), strings.Replace(none, "c\n", "\"c-{{context:namespace}}\"\n", 1)}, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir, tree := t.TempDir(), map[string]string{"runeset.yaml": "name: app\nversion: 1.0.0\n" + tc.manifest, "values/values.yaml": "ns: \"{{context:namespace}}\"\n"}
			for i, cast := range tc.casts {
				tree[fmt.Sprintf("casts/%d.yaml", i+1)] = cast
			}
			files := writeTree(t, dir, tree)
			var got map[string][]string
			printed := captureStdout(t, func() { got = lintAll(t, dir, files, &castOptions{}) })
			for i := range tc.casts {
				errs := got[fmt.Sprintf("casts/%d.yaml", i+1)]
				if i+1 != tc.fails {
					require.Empty(t, errs)
					continue
				}
				require.Len(t, errs, 1)
				if strings.Contains(tc.casts[i], "staging") {
					require.Contains(t, errs[0], "in namespace staging", "the certain one, not the first")
				}
				require.Regexp(t, "configmap c(-default)? is there twice", errs[0])
			}
			warnings := strings.Count(printed, "if this is cast to default, which lint assumed. Set namespace in "+filepath.Join(dir, "runeset.yaml"))
			if tc.warns {
				require.Equal(t, 1, warnings, printed)
			} else {
				require.Zero(t, warnings, printed)
			}
			require.NotContains(t, printed+fmt.Sprint(got), "lint-other-namespace")
		})
	}
}

// A values file can be a pipe, which can be read only once.
func TestLintRuneset_ReadsValuesOnce(t *testing.T) {
	dir := t.TempDir()
	files := writeTree(t, dir, map[string]string{
		"a/runeset.yaml": "name: app\n",
		"a/casts/a.yaml": "configmap:\n  name: \"{{values:n}}\"\n  data: {a: b}\n",
		"a/casts/b.yaml": "configmap:\n  name: \"{{values:n}}\"\n  namespace: default\n  data: {a: b}\n",
		"b/runeset.yaml": "name: app2\n",
		"b/casts/a.yaml": "configmap:\n  name: \"{{values:n}}\"\n  data: {a: b}\n",
	})
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	_, err = w.WriteString("n: c\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	var got map[string][]string
	printed := captureStdout(t, func() {
		got = lintAll(t, dir, files, &castOptions{valuesFiles: []string{fmt.Sprintf("/dev/fd/%d", r.Fd())}})
	})
	for cast, errs := range got {
		require.Empty(t, errs, cast)
	}
	require.Contains(t, printed, "configmap c is there twice in namespace default if")
}

// Casts see the lists in the defaults with their templates resolved.
func TestLintRuneset_ListFromDefaults(t *testing.T) {
	dir := t.TempDir()
	files := writeTree(t, dir, map[string]string{
		"runeset.yaml": "name: app\ndefaults:\n  who: web\n  cms:\n    - {name: \"{{values:who}}-cfg\", namespace: \"{{context:namespace}}\", data: {a: b}}\n",
		"casts/a.yaml": "configmaps: {{context:runeset.defaults.cms}}\n",
		"casts/b.yaml": "configmap:\n  name: web-cfg\n  namespace: default\n  data: {a: b}\n",
	})
	var got map[string][]string
	printed := captureStdout(t, func() { got = lintAll(t, dir, files, &castOptions{}) })
	for cast, errs := range got {
		require.Empty(t, errs, cast)
	}
	require.Contains(t, printed, "configmap web-cfg is there twice in namespace default if")
}

func TestLintRuneset_CantBeRendered(t *testing.T) {
	for name, tc := range map[string]struct {
		tree map[string]string
		want string
	}{
		"broken manifest": {map[string]string{"runeset.yaml": "name: a\n b: c\n", "casts/web.yaml": lintWeb}, "failed to parse runeset.yaml"},
		"no name":         {map[string]string{"runeset.yaml": "version: 1.0.0\n", "casts/web.yaml": lintWeb}, "no manifest name"},
		"no casts":        {map[string]string{"runeset.yaml": "name: app\n"}, "casts"},
		"bad values":      {map[string]string{"runeset.yaml": "name: app\n", "values/v.yaml": "a: [\n", "casts/web.yaml": lintWeb}, "values"},
		"loose file":      {map[string]string{"runeset.yaml": "name: app\n", "loose.yaml": lintWeb, "casts/web.yaml": lintWeb}, "both runeset.yaml and loose manifests"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			got := lintAll(t, dir, writeTree(t, dir, tc.tree), &castOptions{})
			require.Len(t, got["runeset.yaml"], 1)
			require.NotContains(t, got, "casts/web.yaml")
			require.Contains(t, got["runeset.yaml"][0], tc.want)
		})
	}
}

type noNetwork struct{ asked []string }

func (n *noNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	n.asked = append(n.asked, r.URL.String())
	return nil, errors.New("no network in this test")
}

func TestLintRuneset_NeverFetches(t *testing.T) {
	network, old := &noNetwork{}, http.DefaultTransport
	http.DefaultTransport = network
	t.Cleanup(func() { http.DefaultTransport = old })
	t.Setenv("TMPDIR", t.TempDir())
	t.Chdir(t.TempDir())
	writeTree(t, "github.com/org/app", map[string]string{"runeset.yaml": "name: app\n", "casts/web.yaml": "service: {name: web, image: x, scale: 1}\n"})

	for _, args := range [][]string{{"github.com/org/app"}, {"github.com/org/app/runeset.yaml"}, {"./github.com/org/app"}} {
		require.NoError(t, runLintCmd(nil, args), args)
	}
	lintRecursive = true
	t.Cleanup(func() { lintRecursive = false })
	require.NoError(t, runLintCmd(nil, []string{"."}))
	require.Empty(t, network.asked)
	left, err := os.ReadDir(os.TempDir())
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestLintUnits_FilesNextToRunesets(t *testing.T) {
	dir := t.TempDir()
	loose := "service:\n  name: loose\n  image: x\n  scale: 1\n"
	files := writeTree(t, dir, map[string]string{
		"app/runeset.yaml":             "name: app\ndefaults: {image: nginx}\n",
		"app/casts/web.yaml":           lintWeb,
		"app/casts/more/skipped.yaml":  loose,
		"app/values/values.yaml":       "a: b\n",
		"app/templates/part/part.yaml": "a: b\n",
		"app/extra/values.yaml":        "service:\n  name: noimage\n",
		"app/extra/inner/runeset.yaml": "name: inner\ndefaults: {image: nginx}\n",
		"app/extra/inner/casts/a.yaml": lintWeb,
		"app2/runeset.yaml":            "name: app2\ndefaults: {image: nginx}\n",
		"app2/casts/web.yaml":          lintWeb,
		"app-loose/casts/service.yaml": loose,
	})
	// Files named twice are still linted once.
	t.Chdir(dir)
	files = append(files, "app/casts/web.yaml", dir+"//app/runeset.yaml", "app-loose/casts/service.yaml")
	units, skipped := lintUnits(files, &castOptions{})
	require.Len(t, units, 7)
	require.ElementsMatch(t, []string{filepath.Join(dir, "app/casts/more/skipped.yaml"), filepath.Join(dir, "app/extra/values.yaml")}, skipped)
	for file, errs := range lintAll(t, dir, files, &castOptions{}) {
		require.Empty(t, errs, file)
	}
}

func TestLintRuneset_DoesNotShowValues(t *testing.T) {
	dir := t.TempDir()
	files := writeTree(t, dir, map[string]string{
		"runeset.yaml":     "name: app\n",
		"casts/a.yaml":     "secret:\n  name: s\n  data:\n    password: {{ values:password }}\n    user: {{ values:user }}\n",
		"casts/other.yaml": "secret:\n  name: other\n  data:\n    password: {{ values:password }}\n    n: 1\n",
	})
	oldFormat, oldOut := lintOutputFormat, color.Output
	t.Cleanup(func() { lintOutputFormat, color.Output = oldFormat, oldOut })
	for _, lintOutputFormat = range []string{"text", "json"} {
		for _, set := range [][]string{{"password=@hunter2", "user=u"}, {"password=hunter2", "user=a: b"},
			{"password=*hunter2", "user=u"}, {"password=!!int hunter2", "user=u"}, {"password=a\nhunter2: b", "user=u"},
			{"password=a\n    hunter2: b\n    hunter2: c", "user=u"}} {
			var shown bytes.Buffer
			color.Output = &shown
			shown.WriteString(captureStdout(t, func() {
				units, _ := lintUnits(files, &castOptions{setValues: set})
				for _, unit := range units {
					formatter, _, err := unit.lint()
					require.NoError(t, err)
					require.NoError(t, json.NewEncoder(&shown).Encode(formatter.Errors))
				}
			}))
			require.Contains(t, shown.String(), `"message":`)
			require.NotContains(t, shown.String(), "hunter2")
			require.NotContains(t, shown.String(), `"auto_fixable":true`)
		}
	}
}

func TestLint_ReleaseName(t *testing.T) {
	dir := t.TempDir()
	files := writeTree(t, dir, map[string]string{
		"runeset.yaml":   "version: 1.0.0\n",
		"casts/web.yaml": "service:\n  name: {{ context:releaseName }}_\n  image: x\n  scale: 1\n",
	})
	got := lintAll(t, dir, files, &castOptions{releaseName: "mine"})
	require.Empty(t, got["runeset.yaml"])
	require.Contains(t, got["casts/web.yaml"][0], "mine_")
}

func TestLint_ValuesNeedARuneset(t *testing.T) {
	t.Cleanup(func() { lintSetValues = nil })
	lintSetValues = []string{"a=b"}
	file := filepath.Join(t.TempDir(), "a.yaml")
	writeFile(t, file, "configmap:\n  name: a\n  data: {a: b}\n")
	require.ErrorContains(t, runLintCmd(nil, []string{file}), "are for runesets")
}

func TestLint_JSONStaysJSONWithWarnings(t *testing.T) {
	old := lintOutputFormat
	t.Cleanup(func() { lintOutputFormat = old })
	lintOutputFormat = "json"
	out := captureStdout(t, func() {
		require.NoError(t, runLintCmd(nil, []string{"../../../examples/runesets/example-app"}))
	})
	var got struct {
		Files   []string `json:"files"`
		Success bool     `json:"success"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	require.Len(t, got.Files, 5)
	require.True(t, got.Success)
}

func TestLint_WithoutValues(t *testing.T) {
	for in, want := range map[string]string{
		"yaml: line 3: cannot unmarshal !!str `hunter2` into int": "yaml: line 3: cannot unmarshal !!str into int",
		"yaml: cannot decode !!str `hunter2` as a !!int":          "yaml: cannot decode !!str as a !!int",
		"unknown top-level key 'hunter2' at line 6":               "unknown top-level key at line 6",
		"unknown anchor 'hunter2' referenced":                     "unknown anchor referenced",
		`mapping key "a\"hunter2" already defined at line 4`:      "mapping key already defined at line 4",
		"invalid data value for key \"password\"":                 "invalid data value for key \"password\"",
	} {
		require.Equal(t, want, withoutValues(in))
	}
}

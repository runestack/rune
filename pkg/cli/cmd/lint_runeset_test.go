package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/fatih/color"
	"github.com/stretchr/testify/require"
)

// lintAll lints paths and returns the messages by file, relative to dir.
func lintAll(t *testing.T, dir string, files []string, opts *castOptions) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	for _, unit := range lintUnits(files, opts) {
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

func TestLintRuneset_CantBeRendered(t *testing.T) {
	for name, tc := range map[string]struct {
		tree map[string]string
		want string
	}{
		"broken manifest": {map[string]string{"runeset.yaml": "name: [\n", "casts/web.yaml": lintWeb}, "failed to parse runeset.yaml"},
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
		"app2/runeset.yaml":            "name: app2\ndefaults: {image: nginx}\n",
		"app2/casts/web.yaml":          lintWeb,
		"app-loose/casts/service.yaml": loose,
	})
	// Files named twice are still linted once.
	files = append(files, filepath.Join(dir, "app/casts/web.yaml"), dir+"//app/runeset.yaml", dir+"//app/extra/values.yaml")
	require.Len(t, lintUnits(files, &castOptions{}), 7)
	got := lintAll(t, dir, files, &castOptions{})
	require.Len(t, got, 7)
	for file, errs := range got {
		if file == "app/extra/values.yaml" {
			require.NotEmpty(t, errs, "cast doesn't render it, so it's linted as it is")
		} else {
			require.Empty(t, errs, file)
		}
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
		for _, set := range [][]string{{"password=@hunter2", "user=u"}, {"password=hunter2", "user=a: b"}} {
			var shown bytes.Buffer
			color.Output = &shown
			shown.WriteString(captureStdout(t, func() {
				for _, unit := range lintUnits(files, &castOptions{setValues: set}) {
					formatter, _, err := unit.lint()
					require.NoError(t, err)
					require.NoError(t, json.NewEncoder(&shown).Encode(formatter.Errors))
				}
			}))
			require.Contains(t, shown.String(), "failed to parse YAML")
			require.NotContains(t, shown.String(), "hunter2")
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

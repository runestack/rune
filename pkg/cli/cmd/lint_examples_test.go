package cmd

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLint_Examples keeps every example castable: people copy them.
func TestLint_Examples(t *testing.T) {
	const root = "../../../examples"
	notRune := map[string]bool{
		"github-actions/rune-deploy.yml":           true,
		"logging/log-generator/docker-compose.yml": true,
	}
	linted := 0
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(filepath.ToSlash(path), root+"/")
		if entry.IsDir() {
			// A runeset is linted as a whole: its casts are templates.
			if sets, _ := filepath.Glob(filepath.Join(path, "runeset.y*ml")); len(sets) == 0 {
				return nil
			}
			linted++
			lintExample(t, name, path)
			return fs.SkipDir
		}
		switch filepath.Ext(path) {
		case ".yaml", ".yml", ".toml":
		default:
			return nil
		}
		if !notRune[name] {
			linted++
			lintExample(t, name, path)
		}
		return nil
	}))
	require.Greater(t, linted, 10)
}

func lintExample(t *testing.T, name, path string) {
	t.Run(name, func(t *testing.T) {
		old := lintOutputFormat
		t.Cleanup(func() { lintOutputFormat = old })
		lintOutputFormat = "json" // the text output puts the reasons on stderr
		var err error
		out := captureStdout(t, func() { err = runLintCmd(nil, []string{path}) })
		if name == "rune-hello-world/service-invalid.yaml" {
			require.Error(t, err, "this example shows what lint refuses")
			require.Contains(t, out, "unknown field 'invalidField'")
			return
		}
		require.NoError(t, err, out)
	})
}

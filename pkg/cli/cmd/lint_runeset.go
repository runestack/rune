package cmd

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/types"
)

// lintUnit is one line of lint output.
type lintUnit struct {
	path string
	lint func() (*format.ErrorFormatter, int, error)
}

// lintUnits turns files into what to lint, each once. A runeset.yaml stands for
// its whole runeset, so the files that are rendered with it are left out: they
// mean nothing on their own.
func lintUnits(files []string, opts *castOptions) []lintUnit {
	roots, seen := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		if filepath.Base(f) == "runeset.yaml" {
			roots[filepath.Dir(f)] = true
		}
	}
	var units []lintUnit
	for _, f := range files {
		if seen[filepath.Clean(f)] {
			continue
		}
		seen[filepath.Clean(f)] = true
		switch {
		case filepath.Base(f) == "runeset.yaml":
			units = append(units, lintRuneset(filepath.Dir(f), opts)...)
		case renderedWith(roots, f):
		default:
			units = append(units, lintUnit{path: f, lint: func() (*format.ErrorFormatter, int, error) {
				data, err := os.ReadFile(f)
				if err != nil {
					return nil, 0, err
				}
				formatter, fixes := lintFile(f, data)
				return formatter, fixes, nil
			}})
		}
	}
	return units
}

// renderedWith reports whether file is a part of a runeset in roots. Cast only
// takes casts from the top of casts/, so others there are not.
func renderedWith(roots map[string]bool, file string) bool {
	dir := filepath.Dir(file)
	if filepath.Base(dir) == "casts" && roots[filepath.Dir(dir)] {
		return true
	}
	for ; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if name := filepath.Base(dir); (name == "values" || name == "templates") && roots[filepath.Dir(dir)] {
			return true
		}
	}
	return false
}

// lintRuneset renders the runeset in root as cast does, and lints each cast as
// rendered. If that isn't possible, the error is reported for runeset.yaml.
func lintRuneset(root string, opts *castOptions) []lintUnit {
	manifest := filepath.Join(root, "runeset.yaml")
	ctx, casts, values, err := prepareRuneset(root, opts)
	units := []lintUnit{{path: manifest, lint: func() (*format.ErrorFormatter, int, error) {
		formatter := newLintFormatter(manifest, nil)
		if err != nil {
			formatter.PrintError(err.Error(), 0)
		}
		return formatter, 0, nil
	}}}
	for _, cast := range casts {
		units = append(units, lintUnit{path: cast, lint: func() (*format.ErrorFormatter, int, error) {
			formatter := lintRunesetCast(ctx, cast, values)
			for i := range formatter.Errors {
				formatter.Errors[i].AutoFixable = false // it would have to edit the template
			}
			return formatter, 0, nil
		}})
	}
	return units
}

func prepareRuneset(root string, opts *castOptions) (types.RunesetContext, []string, map[string]interface{}, error) {
	none := types.RunesetContext{}
	if _, err := resolveCastSource([]string{root}, opts); err != nil {
		return none, nil, nil, err
	}
	mf, err := types.ParseRunesetManifest(filepath.Join(root, "runeset.yaml"))
	if err != nil {
		return none, nil, nil, err
	}
	ctx := buildContextFromManifest(mf, opts)
	if ctx.Namespace == "" {
		ctx.Namespace = "default"
	}
	values, err := mergeRunesetValuesTemplated(mf, root, ctx.GetValues(), opts)
	if err != nil {
		return none, nil, nil, err
	}
	casts, err := gatherRunesetCasts(filepath.Join(root, "casts"))
	return ctx, casts, values, err
}

func lintRunesetCast(ctx types.RunesetContext, cast string, values map[string]interface{}) *format.ErrorFormatter {
	root := filepath.Dir(filepath.Dir(cast))
	rendered, err := renderRunesetCasts(root, []string{cast}, values, ctx.GetValues())
	if err != nil {
		formatter := newLintFormatter(cast, nil)
		msg := strings.TrimPrefix(err.Error(), "render error in "+cast+": ")
		if strings.Contains(msg, "missing values:") {
			msg += ". Give it a default, or pass it with --values or --set"
		}
		formatter.PrintError(msg, 0)
		return formatter
	}

	// Without the rendered lines, as they can hold secret values.
	formatter := newLintFormatter(cast, nil)
	// Line numbers are found by the namespace as written, so it isn't defaulted here.
	cf, err := types.ParseCastFileFromBytes(rendered[0], "")
	if err != nil {
		formatter.PrintError(asRendered(err), 0)
		return formatter
	}
	printLintWarnings(cf)
	for _, e := range cf.Lint() {
		formatter.PrintError(asRendered(e), 0)
	}
	if len(formatter.Errors) > 0 {
		return formatter
	}
	out := &renderedRelease{namespace: ctx.Namespace, payloads: newCastPayloads()}
	if err := collectRenderedCasts(out, rendered, []string{filepath.Base(cast)}, ctx.Namespace); err != nil {
		formatter.PrintError(err.Error(), 0)
	} else if err := out.lint(); err != nil {
		formatter.PrintError(err.Error(), 0)
	}
	return formatter
}

// asRendered keeps a line number in err from being looked up in the source file.
func asRendered(err error) string {
	if msg := err.Error(); strings.Contains(msg, "line ") {
		return msg + " (in the rendered cast, see 'rune cast --render')"
	}
	return err.Error()
}

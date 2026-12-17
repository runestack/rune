package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/types"
)

// lintUnit is one line of lint output.
type lintUnit struct {
	path string
	lint func() (*format.ErrorFormatter, int, error)
}

// lintUnits turns files into what to lint. A runeset.yaml stands for its whole
// runeset, whose casts and values mean nothing on their own. Its other files in
// files are left out, unless they were asked for by name in args.
func lintUnits(files, args []string, opts *castOptions) []lintUnit {
	var roots []string
	for _, f := range files {
		if filepath.Base(f) == "runeset.yaml" {
			roots = append(roots, filepath.Dir(f))
		}
	}
	var units []lintUnit
	for _, f := range files {
		switch {
		case filepath.Base(f) == "runeset.yaml":
			units = append(units, lintRuneset(filepath.Dir(f), opts)...)
		case !slices.Contains(args, f) && slices.ContainsFunc(roots, func(root string) bool { return isUnder(root, f) }):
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

func isUnder(dir, file string) bool {
	rel, err := filepath.Rel(dir, file)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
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
			return lintRunesetCast(ctx, cast, values), 0, nil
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

	// The rendered text, since that's what the line numbers refer to.
	formatter := newLintFormatter(cast, rendered[0])
	// Line numbers are found by the namespace as written, so it isn't defaulted here.
	cf, err := types.ParseCastFileFromBytes(rendered[0], "")
	if err != nil {
		formatter.PrintError(asRendered(err), formatter.ExtractLineNumber(err.Error()))
		return formatter
	}
	printLintWarnings(cf)
	for _, e := range cf.Lint() {
		formatter.PrintError(asRendered(e), formatter.ExtractLineNumber(e.Error()))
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

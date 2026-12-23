package cmd

import (
	"os"
	"path/filepath"
	"regexp"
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

// lintUnits turns files into what to lint, each once. A runeset.yaml stands for
// its whole runeset, as the files in it may mean nothing on their own. The ones
// that aren't known to be a part of it are returned as skipped.
func lintUnits(files []string, opts *castOptions) (units []lintUnit, skipped []string) {
	roots, seen := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		if filepath.Base(f) == "runeset.yaml" {
			roots[filepath.Dir(absPath(f))] = true
		}
	}
	for _, f := range files {
		if seen[absPath(f)] {
			continue
		}
		seen[absPath(f)] = true
		if filepath.Base(f) == "runeset.yaml" {
			units = append(units, lintRuneset(filepath.Dir(f), opts)...)
			continue
		}
		if inside, known := inRuneset(roots, absPath(f)); inside {
			if !known {
				skipped = append(skipped, f)
			}
			continue
		}
		units = append(units, lintUnit{path: f, lint: func() (*format.ErrorFormatter, int, error) {
			data, err := os.ReadFile(f)
			if err != nil {
				return nil, 0, err
			}
			formatter, fixes := lintFile(f, data)
			return formatter, fixes, nil
		}})
	}
	return units, skipped
}

func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// inRuneset reports whether file is inside a runeset, and in a place where cast
// looks for files. That is only the top of casts/.
func inRuneset(roots map[string]bool, file string) (inside, known bool) {
	root := filepath.Dir(file)
	for !roots[root] {
		if root == filepath.Dir(root) {
			return false, false
		}
		root = filepath.Dir(root)
	}
	rel := strings.Split(strings.TrimPrefix(file, root+string(filepath.Separator)), string(filepath.Separator))
	return true, rel[0] == "values" || rel[0] == "templates" || (rel[0] == "casts" && len(rel) == 2)
}

// lintRuneset renders the runeset in root as cast does, and lints each cast as
// rendered. If that isn't possible, the error is reported for runeset.yaml.
func lintRuneset(root string, opts *castOptions) []lintUnit {
	manifest := filepath.Join(root, "runeset.yaml")
	ctx, casts, values, err := prepareRuneset(root, opts)
	units := []lintUnit{{path: manifest, lint: func() (*format.ErrorFormatter, int, error) {
		formatter := newLintFormatter(manifest, nil)
		if err != nil {
			formatter.PrintError(withoutValues(err.Error()), 0)
		}
		return notFixable(formatter), 0, nil
	}}}
	whole := &renderedRelease{}
	for _, cast := range casts {
		units = append(units, lintUnit{path: cast, lint: func() (*format.ErrorFormatter, int, error) {
			return notFixable(lintRunesetCast(ctx, cast, values, whole)), 0, nil
		}})
	}
	return units
}

// notFixable is for errors in what a runeset renders to, as --fix can't edit that.
func notFixable(f *format.ErrorFormatter) *format.ErrorFormatter {
	for i := range f.Errors {
		f.Errors[i].AutoFixable = false
	}
	return f
}

func prepareRuneset(root string, opts *castOptions) (types.RunesetContext, []string, map[string]interface{}, error) {
	none := types.RunesetContext{}
	// With an absolute path, as one that starts with github.com/ would be fetched.
	if _, err := resolveCastSource([]string{absPath(root)}, opts); err != nil {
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

// lintRunesetCast adds the resources of cast to whole, which holds those of the
// casts before it, unless some are there already.
func lintRunesetCast(ctx types.RunesetContext, cast string, values map[string]interface{}, whole *renderedRelease) *format.ErrorFormatter {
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
	if err := collectRenderedCasts(out, rendered, []string{filepath.Base(cast)}, false); err != nil {
		formatter.PrintError(err.Error(), 0)
	} else if err := out.lint(); err != nil {
		formatter.PrintError(err.Error(), 0)
	} else {
		both := &renderedRelease{resources: slices.Concat(whole.resources, out.resources)}
		if err := both.refuseDuplicates(false); err != nil {
			formatter.PrintError(err.Error(), 0)
		} else {
			whole.resources = both.resources
		}
	}
	return formatter
}

// asRendered keeps a line number in err from being looked up in the source file.
func asRendered(err error) string {
	msg := withoutValues(err.Error())
	if strings.Contains(msg, "line ") {
		msg += " (in the rendered cast, see 'rune cast --render')"
	}
	return msg
}

var quotedByYAML = regexp.MustCompile("(!!\\w+) `[^`]*`|(unknown (?:anchor|top-level key)) '[^']*'|(mapping key) \"(?:[^\"\\\\]|\\\\.)*\"")

// withoutValues removes what YAML errors quote, which can be a secret value.
func withoutValues(msg string) string {
	return quotedByYAML.ReplaceAllString(msg, "$1$2$3")
}

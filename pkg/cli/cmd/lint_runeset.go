package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/release"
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
	ctx, casts, values, err := prepareRuneset(root, opts, "default")
	units := []lintUnit{{path: manifest, lint: func() (*format.ErrorFormatter, int, error) {
		formatter := newLintFormatter(manifest, nil)
		if err != nil {
			formatter.PrintError(withoutValues(err.Error()), 0)
		}
		return notFixable(formatter), 0, nil
	}}}
	whole := &lintedRuneset{root: root, opts: opts, warned: map[types.OwnerRef]bool{}}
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

// prepareRuneset uses the namespace assumed if the runeset doesn't set one.
func prepareRuneset(root string, opts *castOptions, assumed string) (types.RunesetContext, []string, map[string]interface{}, error) {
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
		ctx.Namespace = assumed
	}
	values, err := mergeRunesetValuesTemplated(mf, root, ctx.GetValues(), opts)
	if err != nil {
		return none, nil, nil, err
	}
	casts, err := gatherRunesetCasts(filepath.Join(root, "casts"))
	return ctx, casts, values, err
}

// lintedRuneset is what the casts of a runeset that were linted so far render to.
type lintedRuneset struct {
	root      string
	opts      *castOptions
	casts     []string
	resources []release.DesiredResource
	warned    map[types.OwnerRef]bool
}

// add returns an error, and leaves out the resources, if some are there already.
// If that is only so in the namespace that lint assumed, it warns.
func (l *lintedRuneset) add(cast string, resources []release.DesiredResource) error {
	all := slices.Concat(l.resources, resources)
	casts := append(slices.Clone(l.casts), cast)
	if twice := duplicates(all); len(twice) > 0 {
		depends := l.dependOnNamespace(casts, twice)
		for _, ref := range twice {
			if !slices.Contains(depends, ref) {
				return duplicateError(ref, false)
			}
		}
		for _, ref := range depends {
			if !l.warned[ref] {
				printLintWarning(fmt.Sprintf("%s %s is there twice if this is cast to namespace %s, which lint assumed. Set namespace in runeset.yaml to settle it", ref.ResourceType, ref.Name, ref.Namespace))
				l.warned[ref] = true
			}
		}
	}
	l.casts, l.resources = casts, all
	return nil
}

// dependOnNamespace returns those of twice that aren't there twice when casts
// are cast to another namespace than the assumed one.
func (l *lintedRuneset) dependOnNamespace(casts []string, twice []types.OwnerRef) []types.OwnerRef {
	const other = "lint-other-namespace"
	ctx, _, values, err := prepareRuneset(l.root, l.opts, other)
	if err != nil || ctx.Namespace != other {
		return nil
	}
	rendered, err := renderRunesetCasts(l.root, casts, values, ctx.GetValues())
	if err != nil {
		return nil
	}
	out := &renderedRelease{namespace: other, payloads: newCastPayloads()}
	if err := collectRenderedCasts(out, rendered, casts, false); err != nil {
		return nil
	}
	still := duplicates(out.resources)
	return slices.DeleteFunc(slices.Clone(twice), func(ref types.OwnerRef) bool {
		there := ref
		there.Namespace = other
		return slices.Contains(still, ref) || slices.Contains(still, there)
	})
}

// lintRunesetCast adds the resources of cast to whole.
func lintRunesetCast(ctx types.RunesetContext, cast string, values map[string]interface{}, whole *lintedRuneset) *format.ErrorFormatter {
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
	} else if err := whole.add(cast, out.resources); err != nil {
		formatter.PrintError(err.Error(), 0)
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

package cmd

import (
	"fmt"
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
	whole, err := prepareRuneset(root, opts)
	units := []lintUnit{{path: manifest, lint: func() (*format.ErrorFormatter, int, error) {
		formatter := newLintFormatter(manifest, nil)
		if err != nil {
			formatter.PrintError(withoutValues(err.Error()), 0)
		}
		return notFixable(formatter), 0, nil
	}}}
	if err != nil {
		return units
	}
	for _, cast := range whole.casts {
		units = append(units, lintUnit{path: cast, lint: func() (*format.ErrorFormatter, int, error) {
			return notFixable(lintRunesetCast(cast, whole)), 0, nil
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

// assumedNamespace is where lint puts resources if nothing says where, and
// otherNamespace is for finding out what depends on that.
const (
	assumedNamespace = "default"
	otherNamespace   = "lint-other-namespace"
)

// lintedRuneset is a runeset, and what its casts that were linted so far render to.
type lintedRuneset struct {
	manifest       string
	casts          []string
	assumed, other lintTarget
	warned         map[types.OwnerRef]bool
}

// lintTarget is a runeset as it is for one namespace. refs of the two targets
// have the same order.
type lintTarget struct {
	ctx    types.RunesetContext
	values map[string]interface{}
	refs   []types.OwnerRef
}

func prepareRuneset(root string, opts *castOptions) (*lintedRuneset, error) {
	// With an absolute path, as one that starts with github.com/ would be fetched.
	if _, err := resolveCastSource([]string{absPath(root)}, opts); err != nil {
		return nil, err
	}
	l := &lintedRuneset{manifest: filepath.Join(root, "runeset.yaml"), warned: map[types.OwnerRef]bool{}}
	mf, err := types.ParseRunesetManifest(l.manifest)
	if err != nil {
		return nil, err
	}
	// Read once, as a values file can be a pipe.
	raw, err := mergeRunesetValues(mf, root, opts)
	if err != nil {
		return nil, err
	}
	for target, namespace := range map[*lintTarget]string{&l.assumed: assumedNamespace, &l.other: otherNamespace} {
		target.ctx = buildContextFromManifest(mf, opts)
		if target.ctx.Namespace == "" {
			target.ctx.Namespace = namespace
		}
		target.values = copyValue(raw).(map[string]interface{})
		if err := resolveRunesetValues(root, target.values, target.ctx.GetValues()); err != nil {
			return nil, err
		}
	}
	l.casts, err = gatherRunesetCasts(filepath.Join(root, "casts"))
	return l, err
}

func copyValue(v interface{}) interface{} {
	switch v := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(v))
		for k, e := range v {
			out[k] = copyValue(e)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, e := range v {
			out[i] = copyValue(e)
		}
		return out
	}
	return v
}

// add returns an error, and leaves out the resources of cast, if one of them is
// there already. If that is only so in the namespace that lint assumed, it warns.
func (l *lintedRuneset) add(cast string) error {
	here, err := l.assumed.refsOf(cast)
	if err != nil {
		return err
	}
	elsewhere, err := l.other.refsOf(cast)
	if err != nil || len(elsewhere) != len(here) {
		elsewhere = here
	}
	here, elsewhere = slices.Concat(l.assumed.refs, here), slices.Concat(l.other.refs, elsewhere)

	var depends []types.OwnerRef
	for _, ref := range duplicates(here) {
		var also []types.OwnerRef
		for i := range here {
			if here[i] == ref {
				also = append(also, elsewhere[i])
			}
		}
		if len(duplicates(also)) > 0 {
			return duplicateError(ref, false)
		}
		depends = append(depends, ref)
	}
	for _, ref := range depends {
		if !l.warned[ref] {
			printLintWarning(fmt.Sprintf("%s %s is there twice in namespace %s if this is cast to %s, which lint assumed. Set namespace in %s to settle it", ref.ResourceType, ref.Name, ref.Namespace, assumedNamespace, l.manifest))
			l.warned[ref] = true
		}
	}
	l.assumed.refs, l.other.refs = here, elsewhere
	return nil
}

// refsOf returns the resources of cast in the order of the file.
func (t *lintTarget) refsOf(cast string) ([]types.OwnerRef, error) {
	rendered, err := renderRunesetCasts(filepath.Dir(filepath.Dir(cast)), []string{cast}, t.values, t.ctx.GetValues())
	if err != nil {
		return nil, err
	}
	cf, err := types.ParseCastFileFromBytes(rendered[0], t.ctx.Namespace)
	if err != nil {
		return nil, err
	}
	out := &renderedRelease{namespace: t.ctx.Namespace, payloads: newCastPayloads()}
	if err := extractResources(out, cf, filepath.Base(cast)); err != nil {
		return nil, err
	}
	refs := make([]types.OwnerRef, 0, len(out.resources))
	for _, res := range out.resources {
		refs = append(refs, res.Ref)
	}
	return refs, nil
}

// lintRunesetCast adds the resources of cast to whole.
func lintRunesetCast(cast string, whole *lintedRuneset) *format.ErrorFormatter {
	ctx, values := whole.assumed.ctx, whole.assumed.values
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
	} else if err := whole.add(cast); err != nil {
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

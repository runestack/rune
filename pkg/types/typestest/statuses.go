// Package typestest helps tests check that code handles every value of a
// pkg/types enum, including ones added after the test was written.
package typestest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/types"
)

// InstanceStatuses reads every InstanceStatus constant from pkg/types' source.
func InstanceStatuses(t testing.TB) []types.InstanceStatus {
	t.Helper()
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate pkg/types")
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(self), "..", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var out []types.InstanceStatus
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			out = append(out, statusConstants(n)...)
			return true
		})
	}
	for _, want := range []types.InstanceStatus{types.InstanceStatusRunning, types.InstanceStatusInitializing} {
		if !slices.Contains(out, want) {
			t.Fatalf("%s not found among the constants: the parser missed them", want)
		}
	}
	return out
}

// statusConstants gives the values n declares, if it declares InstanceStatus
// constants with string literals.
func statusConstants(n ast.Node) []types.InstanceStatus {
	spec, ok := n.(*ast.ValueSpec)
	if !ok {
		return nil
	}
	if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "InstanceStatus" {
		return nil
	}
	var out []types.InstanceStatus
	for _, v := range spec.Values {
		lit, ok := v.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			continue
		}
		if s, err := strconv.Unquote(lit.Value); err == nil {
			out = append(out, types.InstanceStatus(s))
		}
	}
	return out
}

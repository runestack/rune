package driver

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A driver from New is wrapped, so a type assertion on it misses the driver's
// optional interfaces, and the feature behind them is skipped without an error.
// Only As looks behind the wrapper. New code that asserts still compiles, so
// this looks for it.
func TestOptionalInterfacesAreFoundWithAs(t *testing.T) {
	const pkgPath = "github.com/runestack/rune/pkg/storage/driver"
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	seen := 0
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			inPackage := filepath.Dir(path) == filepath.Join(root, "pkg/storage/driver")
			if !inPackage && !bytes.Contains(src, []byte(strconv.Quote(pkgPath))) {
				return nil
			}
			seen++
			for _, at := range driverAssertions(t, path, src, pkgPath, inPackage) {
				if filepath.Base(path) != "hide_secrets.go" {
					t.Errorf("%s: use driver.As instead of a type assertion", at)
				}
			}
			return nil
		}))
	}
	require.Greater(t, seen, 10, "the search has to find the code that uses drivers")
}

func TestDriverAssertions(t *testing.T) {
	src := `package p
import sd "example.com/driver"
func f(d sd.Driver) {
	_, _ = d.(sd.SnapshotCleaner)
	switch d.(type) { case sd.DiskDescriber: }
	_, _ = any(d).(error)
}`
	require.Equal(t, []string{"p.go:4:12", "p.go:5:25"}, driverAssertions(t, "p.go", []byte(src), "example.com/driver", false))
}

// driverAssertions returns where src asserts or switches to a type of the
// driver package. inPackage is for a file of that package itself.
func driverAssertions(t *testing.T, path string, src []byte, pkgPath string, inPackage bool) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, 0)
	require.NoError(t, err)
	name := "driver"
	for _, imp := range file.Imports {
		if imp.Path.Value == strconv.Quote(pkgPath) && imp.Name != nil {
			name = imp.Name.Name
		}
	}
	var found []string
	check := func(e ast.Expr) {
		sel, ok := e.(*ast.SelectorExpr)
		if ok {
			x, isIdent := sel.X.(*ast.Ident)
			ok = isIdent && x.Name == name
		}
		if id, isIdent := e.(*ast.Ident); ok || (inPackage && isIdent && id.IsExported()) {
			found = append(found, fset.Position(e.Pos()).String())
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.TypeAssertExpr:
			check(n.Type)
		case *ast.TypeSwitchStmt:
			for _, c := range n.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					check(e)
				}
			}
		}
		return true
	})
	return found
}

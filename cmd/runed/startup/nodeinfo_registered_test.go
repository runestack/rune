package startup

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// Nothing downstream fails if the node inventory is never registered:
// `runed` boots fine, every command works, and the only symptom is that
// `rune describe node` says the node does not exist and `rune status`
// silently loses its probe line. TestSubsystemOrder keeps registerNodeInfo
// in the list; this checks that it registers what it builds.
func TestNodeInfoSubsystemRegistered(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, 0)
	if err != nil {
		t.Fatalf("parse node.go: %v", err)
	}
	var register *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "registerNodeInfo" {
			register = fn
		}
	}
	if register == nil {
		t.Fatal("could not find registerNodeInfo in node.go; " +
			"if the shape changed, rewrite this guard rather than deleting it")
	}

	constructedAs := assignedFromCall(register, "nodeinfo", "New")
	if constructedAs == "" {
		t.Fatal("registerNodeInfo must call nodeinfo.New and assign the result: without it no " +
			"node record is ever written, and `rune describe node` reports the node as absent " +
			"on a perfectly healthy box")
	}
	if !registersIdent(register, constructedAs) {
		t.Errorf("the value from nodeinfo.New (%q) must be passed to agent.Register; constructing "+
			"a subsystem and not registering it is a silent no-op", constructedAs)
	}
}

// The provider is selected from the flag, not hardcoded. A hardcoded
// NVIDIASMIProvider would fork nvidia-smi on every GPU-less machine in
// the fleet and take away `--gpu-provider=none`, the operator's
// guarantee that nothing is probed.
func TestGPUProviderComesFromTheFlag(t *testing.T) {
	src, err := parser.ParseFile(token.NewFileSet(), "node.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse node.go: %v", err)
	}
	var found bool
	ast.Inspect(src, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SelectProvider" {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "nodeinfo" {
			return true
		}
		for _, arg := range call.Args {
			if s, ok := arg.(*ast.SelectorExpr); ok && strings.Contains(s.Sel.Name, "GPUProvider") {
				found = true
			}
		}
		return true
	})
	if !found {
		t.Error("nodeinfo.SelectProvider must be called with flags.GPUProvider: hardcoding a " +
			"provider forks a probe on every GPU-less machine and removes --gpu-provider=none")
	}
}

// assignedFromCall returns the name the result of pkg.Fn(...) was assigned
// to inside fn, or "" when there is no such call. Only the first result is
// considered; a second (an error) is ignored.
func assignedFromCall(fn *ast.FuncDecl, pkg, name string) string {
	var found string
	ast.Inspect(fn, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) == 0 || len(assign.Rhs) != 1 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); !ok || id.Name != pkg {
			return true
		}
		if id, ok := assign.Lhs[0].(*ast.Ident); ok {
			found = id.Name
		}
		return false
	})
	return found
}

// registersIdent reports whether fn contains a call to .Register(ident).
func registersIdent(fn *ast.FuncDecl, ident string) bool {
	var found bool
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Register" || len(call.Args) != 1 {
			return true
		}
		if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == ident {
			found = true
		}
		return true
	})
	return found
}

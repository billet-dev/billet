package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// A NODE THAT ASKS FOR DIRECT LOOPS IS GIVEN THEM, AND ONLY THEN (#1498): openRootPool calls the
// disk's WithDirectLoops under node.firecracker.root_pool.direct_loops and nowhere else, read
// from its source since a node cannot be started on a pool here. While #1719 is open the
// config refuses the setting, so this is the wiring the exclusion's change turns on.
func TestTheDirectLoopsSettingIsWhatGivesTheDiskItsLoops(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "rootpool.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	var guarded, calls int

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}

		ast.Inspect(fn, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithDirectLoops" {
					calls++
				}
			case *ast.IfStmt:
				cond, ok := n.Cond.(*ast.SelectorExpr)
				if !ok || cond.Sel.Name != "DirectLoops" || fn.Name.Name != "openRootPool" {
					return true
				}

				ast.Inspect(n.Body, func(m ast.Node) bool {
					if call, ok := m.(*ast.CallExpr); ok {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithDirectLoops" {
							guarded++
						}
					}

					return true
				})
			}

			return true
		})
	}

	if calls != 1 || guarded != 1 {
		t.Fatalf("rootpool.go calls WithDirectLoops %d times, %d of them in openRootPool under the "+
			"DirectLoops setting; want one, under it", calls, guarded)
	}
}

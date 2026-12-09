package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// A NODE THAT ASKS FOR DIRECT LOOPS IS GIVEN THEM, AND ONLY THEN (#1498): openRootPool calls the
// disk's WithDirectLoops under node.firecracker.root_pool.direct_loops and nowhere else, read
// from its source since a node cannot be started on a pool here; and only with the gate over
// the host's guest-disks rules (#1719), which TestDirectLoopsAreMadeOnlyOnProofOfTheRules holds.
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

	// AND ITS ONE ARGUMENT IS THE GATE OVER THE RULES' PROOF, asked before each loop.
	gated := false
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "WithDirectLoops" || len(call.Args) != 1 {
			return true
		}
		ident, ok := call.Args[0].(*ast.Ident)
		gated = ok && ident.Name == "proved"

		return true
	})
	assigned := false
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		if ident, ok := assign.Lhs[0].(*ast.Ident); !ok || ident.Name != "proved" {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, ok := call.Fun.(*ast.Ident)
		if !ok || fn.Name != "newDirectLoopsGate" || len(call.Args) != 2 {
			return true
		}
		files, ok := call.Args[1].(*ast.SelectorExpr)
		assigned = ok && files.Sel.Name == "GuestDisksRuleFiles"

		return true
	})
	if !gated || !assigned {
		t.Fatalf("openRootPool gives the disk its loops without the rules' gate (gated %v, the gate over the "+
			"rules %v)", gated, assigned)
	}
}

package workspacectl

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// A DISCARD NAMING GENERATIONS GOES ONLY TO A NODE AT THE WIRE THAT REMOVES THEM (#514), and one
// naming none at the workspace store's wire, as before.
func TestADiscardOfGenerationsWaitsForTheWireThatRemovesThem(t *testing.T) {
	t.Parallel()

	if got := discardWire([]string{"0123456789abcdef0123456789abcdef"}); got < nodeapi.VersionSealedSuspends ||
		got < nodeapi.VersionWorkspaceStore {
		t.Errorf("a discard naming a generation is sent at wire %d, below %d", got, nodeapi.VersionSealedSuspends)
	}

	if got := discardWire(nil); got != nodeapi.VersionWorkspaceStore {
		t.Errorf("a discard naming none is sent at wire %d, want %d", got, nodeapi.VersionWorkspaceStore)
	}
}

// THE DESTROY ASKS ITS DISCARD AT discardWire OF THE GENERATIONS IT NAMES, AND NAMES THEM WHEREVER
// IT ASKS (#514): reconcile.go's one CommandWorkspaceDiscard dispatch takes its floor from
// discardWire(ids), the ids it sends, and no statement in its function sets ids to nil, as the
// decommissioned host's discard once did. A structural test, because a generation reaches a
// destroy here only through a whole suspend.
func TestTheDestroyAsksItsDiscardAtTheWireOfWhatItNames(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "reconcile.go", nil, 0)
	if err != nil {
		t.Fatalf("parse reconcile.go: %v", err)
	}

	var (
		dispatches int
		floored    bool
		holder     *ast.FuncDecl
	)

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}

		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 5 {
				return true
			}

			kind, ok := call.Args[2].(*ast.SelectorExpr)
			if !ok || kind.Sel.Name != "CommandWorkspaceDiscard" {
				return true
			}

			dispatches++
			holder = fn

			ast.Inspect(call.Args[4], func(n ast.Node) bool {
				kv, ok := n.(*ast.KeyValueExpr)
				if !ok {
					return true
				}

				if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "MinWire" {
					return true
				}

				if floor, ok := kv.Value.(*ast.CallExpr); ok && len(floor.Args) == 1 {
					fun, isIdent := floor.Fun.(*ast.Ident)
					arg, argIdent := floor.Args[0].(*ast.Ident)
					floored = isIdent && fun.Name == "discardWire" && argIdent && arg.Name == "ids"
				}

				return true
			})

			return true
		})
	}

	if dispatches != 1 || holder == nil {
		t.Fatalf("reconcile.go dispatches CommandWorkspaceDiscard %d times; this guard checks one", dispatches)
	}

	if !floored {
		t.Error("the discard's floor is not discardWire(ids)")
	}

	ast.Inspect(holder, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}

		for i, lhs := range assign.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Name != "ids" || i >= len(assign.Rhs) {
				continue
			}

			if nilIdent, ok := assign.Rhs[i].(*ast.Ident); ok && nilIdent.Name == "nil" {
				t.Error("the destroy drops the generations it names before a discard")
			}
		}

		return true
	})
}
